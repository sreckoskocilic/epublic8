package model

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"epublic8/internal/errors"
	"epublic8/internal/metrics"
	"epublic8/internal/tracing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func defaultOCRConcurrency() int {
	return max(1, runtime.GOMAXPROCS(0))
}

func LogToolAvailability(logf func(string, ...any)) {
	tools := []string{"pdftotext", "pdffonts", "pdfinfo", "pdfimages", "pdftoppm", "tesseract"}
	for _, t := range tools {
		if _, err := exec.LookPath(t); err != nil {
			logf("tool unavailable: %s (some features may be degraded)", t)
		} else {
			logf("tool available: %s", t)
		}
	}
}

// Footnote marker forms: "1" (pdftotext), "8Cf." and "14 Of" (Tesseract).
var footnoteMarkerRe = regexp.MustCompile(`^(\d{1,3})(?:\s*$|\s*[A-Z])`)

var footnoteReferenceRe = regexp.MustCompile(`\p{L}[.,;:!?"”'’)]?(\d{1,3})(?:\D|$)`)

// Chapter headings look like footnote markers; only a number cited in the text above is a footnote.
func hasFootnoteReference(body []string, number string) bool {
	for _, line := range body {
		for _, m := range footnoteReferenceRe.FindAllStringSubmatch(line, -1) {
			if m[1] == number {
				return true
			}
		}
	}
	return false
}

type ProcessOptions struct {
	SmartOCR        bool
	ForceOCR        bool
	StripHeaders    bool
	StripFootnotes  bool
	StripCaptions   bool
	IncludeClusters []int
	ClusterDefs     []FontCluster
	TextOnly        bool
	PageFrom        int
	PageTo          int
}

type DocumentProcessor struct {
	OCRConcurrencyLimit int

	OCRLanguages []string

	ocrSem chan struct{}
}

type PDFImage struct {
	Name          string
	Data          []byte
	MimeType      string
	PageNum       int
	FigNum        int
	Caption       string
	WidthFraction float64
}

func extractPDFImages(ctx context.Context, pdfPath string, opts ProcessOptions, logf func(string, ...any)) []PDFImage {
	listArgs := []string{"-list"}
	if opts.PageFrom > 0 {
		listArgs = append(listArgs, "-f", strconv.Itoa(opts.PageFrom))
	}
	if opts.PageTo > 0 {
		listArgs = append(listArgs, "-l", strconv.Itoa(opts.PageTo))
	}
	listArgs = append(listArgs, pdfPath)
	listOut, err := exec.CommandContext(ctx, "pdfimages", listArgs...).Output()
	if err != nil {
		logf("pdfimages -list failed: %v", err)
		return nil
	}
	lines := strings.Split(string(listOut), "\n")
	if len(lines) < 3 {
		return nil
	}
	type imgMeta struct{ pageNum, w, h, bpc int }
	var metas []imgMeta
	for _, line := range lines[2:] {
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		page, e1 := strconv.Atoi(fields[0])
		w, e2 := strconv.Atoi(fields[3])
		h, e3 := strconv.Atoi(fields[4])
		bpc, e4 := strconv.Atoi(fields[7])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			continue
		}
		metas = append(metas, imgMeta{page, w, h, bpc})
	}
	if len(metas) == 0 {
		return nil
	}

	tmpDir, err := os.MkdirTemp("", "pdf_imgs_*")
	if err != nil {
		logf("extractPDFImages: failed to create temp dir: %v", err)
		return nil
	}
	defer os.RemoveAll(tmpDir)

	prefix := filepath.Join(tmpDir, "img")
	extractArgs := []string{"-png"}
	if opts.PageFrom > 0 {
		extractArgs = append(extractArgs, "-f", strconv.Itoa(opts.PageFrom))
	}
	if opts.PageTo > 0 {
		extractArgs = append(extractArgs, "-l", strconv.Itoa(opts.PageTo))
	}
	extractArgs = append(extractArgs, pdfPath, prefix)
	if err := exec.CommandContext(ctx, "pdfimages", extractArgs...).Run(); err != nil {
		logf("pdfimages -png failed: %v", err)
		return nil
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		logf("extractPDFImages: failed to read temp dir: %v", err)
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var images []PDFImage
	metaIdx := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		var mimeType string
		switch ext {
		case ".png":
			mimeType = "image/png"
		case ".jpg", ".jpeg":
			mimeType = "image/jpeg"
		default:
			metaIdx++
			continue
		}
		// 1-bit images in PDFs are almost always scan artifacts, not content.
		if metaIdx < len(metas) {
			m := metas[metaIdx]
			if m.w < 64 || m.h < 64 || m.bpc == 1 {
				metaIdx++
				continue
			}
		}
		data, err := os.ReadFile(filepath.Join(tmpDir, entry.Name()))
		if err != nil {
			metaIdx++
			continue
		}
		pageNum := 1
		if metaIdx < len(metas) {
			pageNum = metas[metaIdx].pageNum
		}
		epubName := fmt.Sprintf("img%03d%s", len(images)+1, ext)
		images = append(images, PDFImage{
			Name:          epubName,
			Data:          data,
			MimeType:      mimeType,
			PageNum:       pageNum,
			FigNum:        0,
			Caption:       "",
			WidthFraction: 0,
		})
		metaIdx++
	}
	if len(images) > 0 {
		logf("Extracted %d images from PDF", len(images))
	}
	return images
}

type ProcessResult struct {
	ExtractedText string
	PageCount     int
	Images        []PDFImage
	ProcessingMs  int64
	Language      string
}

func ocrLangToBCP47(lang string) string {
	if idx := strings.Index(lang, "+"); idx >= 0 {
		lang = lang[:idx]
	}
	switch lang {
	case "srp_latn", "hrv":
		return "hr"
	case "srp":
		return "sr"
	case "eng":
		return "en"
	default:
		return "und"
	}
}

func defaultOCRLanguages() []string {
	return []string{"srp_latn+hrv", "srp_latn", "eng"}
}

func NewDocumentProcessor(ocrConcurrencyLimit int, ocrLanguages []string) *DocumentProcessor {
	limit := ocrConcurrencyLimit
	if limit <= 0 {
		limit = defaultOCRConcurrency()
	}
	languages := ocrLanguages
	if len(languages) == 0 {
		languages = defaultOCRLanguages()
	}
	return &DocumentProcessor{
		OCRConcurrencyLimit: limit,
		OCRLanguages:        languages,
		ocrSem:              make(chan struct{}, limit),
	}
}

// A bare subset prefix is not enough: every embedded subset font has one.
var scanFontRe = regexp.MustCompile(`^(?:[A-Z]{6}\+)?(?:F[0-9a-f]{6,}|GlyphLessFont)$`)

func parsePDFFonts(ctx context.Context, pdfPath string) (hasUnmapped, likelyScan bool) {
	out, err := exec.CommandContext(ctx, "pdffonts", pdfPath).Output()
	if err != nil {
		return false, false
	}
	lines := strings.Split(string(out), "\n")
	if len(lines) < 3 {
		return false, false
	}
	// Columns: name(0) type(1) encoding(2) emb(3) sub(4) uni(5) object(6)
	sep := lines[1]
	var colStarts []int
	inDash := false
	for i, c := range sep {
		if c == '-' && !inDash {
			colStarts = append(colStarts, i)
			inDash = true
		} else if c != '-' {
			inDash = false
		}
	}
	if len(colStarts) < 2 {
		return false, false
	}
	nameEnd := colStarts[1]
	canCheckEnc := len(colStarts) >= 7
	var encStart, encEnd, uniStart int
	if canCheckEnc {
		encStart, encEnd, uniStart = colStarts[2], colStarts[3], colStarts[5]
	}
	total, scan := 0, 0
	for _, line := range lines[2:] {
		if len(line) < nameEnd {
			continue
		}
		name := strings.TrimSpace(line[:nameEnd])
		if name == "" {
			continue
		}
		total++
		if scanFontRe.MatchString(name) {
			scan++
		}
		if canCheckEnc && !hasUnmapped && len(line) > uniStart {
			enc := strings.TrimSpace(line[encStart:min(encEnd, len(line))])
			uni := strings.TrimSpace(line[uniStart:min(uniStart+3, len(line))])
			if enc == "Custom" && uni == "no" {
				hasUnmapped = true
			}
		}
	}
	likelyScan = total > 0 && scan == total || mostPagesAreImages(ctx, pdfPath)
	return hasUnmapped, likelyScan
}

func mostPagesAreImages(ctx context.Context, pdfPath string) bool {
	pages := pdfPageCount(ctx, pdfPath)
	pageWidth := pdfPageWidth(ctx, pdfPath)
	if pages == 0 || pageWidth <= 0 {
		return false
	}
	out, err := exec.CommandContext(ctx, "pdfimages", "-list", pdfPath).Output()
	if err != nil {
		return false
	}
	return countFullPageImages(string(out), pageWidth)*10 >= pages*8
}

func countFullPageImages(list string, pageWidthPts float64) int {
	covered := map[string]bool{}
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		if len(f) < 14 || f[2] != "image" {
			continue
		}
		width, err1 := strconv.ParseFloat(f[3], 64)
		ppi, err2 := strconv.ParseFloat(f[12], 64)
		if err1 != nil || err2 != nil || ppi <= 0 {
			continue
		}
		if width/ppi*72 >= 0.8*pageWidthPts {
			covered[f[0]] = true
		}
	}
	return len(covered)
}

func pdfPageWidth(ctx context.Context, pdfPath string) float64 {
	out, err := exec.CommandContext(ctx, "pdfinfo", pdfPath).Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		if rest, ok := strings.CutPrefix(line, "Page size:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				w, _ := strconv.ParseFloat(f[0], 64)
				return w
			}
		}
	}
	return 0
}

// Page count is 0 on the pdftotext path; only the OCR path sets it.
func (p *DocumentProcessor) extractPDFTextFromPath(ctx context.Context, pdfPath string, opts ProcessOptions, logf func(string, ...any)) (string, []PDFImage, int) {
	runOCR := func() (string, []PDFImage, int) {
		if ocr, figs, n := p.extractPDFTextOCR(ctx, pdfPath, opts, logf); ocr != "" {
			logf("OCR complete (%d chars)", len(ocr))
			return p.processFootnotes(ocr, opts), figs, n
		}
		logf("OCR produced no output")
		return "", nil, 0
	}

	if opts.ForceOCR {
		logf("Force OCR enabled, skipping embedded text")
		return runOCR()
	}

	if len(opts.IncludeClusters) > 0 && len(opts.ClusterDefs) > 0 {
		if !p.HasUsableTextLayer(ctx, pdfPath, opts.PageFrom, opts.PageTo) {
			logf("Cluster filtering enabled, using OCR for bounding-box data")
			return runOCR()
		}
		logf("PDF has a usable text layer, ignoring cluster filter")
	}

	if opts.SmartOCR {
		hasUnmapped, likelyScan := parsePDFFonts(ctx, pdfPath)
		if hasUnmapped {
			logf("Custom-encoded fonts detected, skipping pdftotext")
			return runOCR()
		}
		if likelyScan {
			logf("Scan-based PDF detected (embedded OCR fonts), re-rendering pages for fresh OCR")
			if text, figs, n := runOCR(); text != "" {
				return text, figs, n
			}
			logf("OCR produced no output, falling back to pdftotext")
		}
	}

	outFile, err := os.CreateTemp("", "pdftext_*.txt")
	if err != nil {
		return fmt.Sprintf("[PDF Error: %v]", err), nil, 0
	}
	outputFile := outFile.Name()
	outFile.Close()
	defer os.Remove(outputFile)

	pdftextArgs := []string{}
	if opts.PageFrom > 0 {
		pdftextArgs = append(pdftextArgs, "-f", strconv.Itoa(opts.PageFrom))
	}
	if opts.PageTo > 0 {
		pdftextArgs = append(pdftextArgs, "-l", strconv.Itoa(opts.PageTo))
	}
	pdftextArgs = append(pdftextArgs, pdfPath, outputFile)
	cmd := exec.CommandContext(ctx, "pdftotext", pdftextArgs...)
	if err := cmd.Run(); err != nil {
		return fmt.Sprintf("[PDF Error: %v]", err), nil, 0
	}

	text, err := os.ReadFile(outputFile)
	if err != nil {
		return fmt.Sprintf("[PDF Error: %v]", err), nil, 0
	}

	extracted := string(text)
	needOCR := strings.TrimSpace(extracted) == "" || p.hasGarbledCEEncoding(extracted)
	if needOCR {
		if strings.TrimSpace(extracted) == "" {
			logf("pdftotext returned empty text (image-only PDF?), falling back to OCR")
		} else {
			logf("Garbled encoding detected, falling back to OCR")
		}
		if text, figs, n := runOCR(); text != "" {
			return text, figs, n
		}
		logf("OCR produced no output, using pdftotext result")
		return p.processFootnotes(extracted, opts), nil, 0
	}

	var images []PDFImage
	if !opts.TextOnly {
		images = extractPDFImages(ctx, pdfPath, opts, logf)
	}
	return p.processFootnotes(extracted, opts), images, 0
}

func (p *DocumentProcessor) ProcessDocumentFromPath(ctx context.Context, filePath, mimeType string, opts ProcessOptions, logf func(string, ...any)) (*ProcessResult, error) {
	ctx, span := tracing.StartSpan(ctx, "ProcessDocumentFromPath",
		trace.WithAttributes(
			attribute.String("document.mime_type", mimeType),
			attribute.String("document.path", filePath),
			attribute.Bool("ocr.smart", opts.SmartOCR),
			attribute.Bool("ocr.force", opts.ForceOCR),
		),
	)
	defer span.End()

	start := time.Now()
	var extractedText string
	var images []PDFImage
	pageCount := 1
	if mimeType == "application/pdf" {
		var ocrPageCount int
		extractedText, images, ocrPageCount = p.extractPDFTextFromPath(ctx, filePath, opts, logf)
		if ocrPageCount > 0 {
			pageCount = ocrPageCount
		} else if n := pdfPageCount(ctx, filePath); n > 0 {
			pageCount = n
		}
	} else {
		content, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read file: %w", err)
		}
		extractedText = string(content)
	}
	lang := "und"
	if len(p.OCRLanguages) > 0 {
		lang = ocrLangToBCP47(p.OCRLanguages[0])
	}
	result := &ProcessResult{
		ExtractedText: extractedText,
		PageCount:     pageCount,
		Images:        images,
		Language:      lang,
		ProcessingMs:  time.Since(start).Milliseconds(),
	}
	span.SetAttributes(
		attribute.Int("result.page_count", pageCount),
		attribute.Int("result.text_length", len(extractedText)),
		attribute.Int("result.image_count", len(images)),
		attribute.Int64("result.processing_ms", result.ProcessingMs),
	)
	return result, nil
}

func (p *DocumentProcessor) HasUsableTextLayer(ctx context.Context, pdfPath string, pageFrom, pageTo int) bool {
	hasUnmapped, likelyScan := parsePDFFonts(ctx, pdfPath)
	if hasUnmapped || likelyScan {
		return false
	}
	pages := pdfPageCount(ctx, pdfPath)
	if pages == 0 {
		return false
	}
	args := []string{}
	if pageFrom > 0 && pageFrom <= pages {
		args = append(args, "-f", strconv.Itoa(pageFrom))
	} else {
		pageFrom = 1
	}
	if pageTo > 0 && pageTo <= pages {
		args = append(args, "-l", strconv.Itoa(pageTo))
	} else {
		pageTo = pages
	}
	if pageTo < pageFrom {
		return false
	}
	args = append(args, pdfPath, "-")
	out, err := exec.CommandContext(ctx, "pdftotext", args...).Output()
	if err != nil {
		return false
	}
	text := strings.TrimSpace(string(out))
	const minCharsPerPage = 100
	if len([]rune(text)) < minCharsPerPage*(pageTo-pageFrom+1) {
		return false
	}
	return !p.hasGarbledCEEncoding(text)
}

// Some CE fonts map diacritics to !"#$ or to 2, 7, 9, / inside words ("izme9u").
func (p *DocumentProcessor) hasGarbledCEEncoding(text string) bool {
	runes := []rune(text)
	n := len(runes)
	if n == 0 {
		return false
	}
	isLetter := func(c rune) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	const windowSize = 500
	offsets := [4]int{0, n / 4, n / 2, 3 * n / 4}
	suspiciousCount := 0
	var prevEnd int
	for _, start := range offsets {
		if start < prevEnd {
			start = prevEnd
		}
		if start >= n {
			break
		}
		end := min(start+windowSize, n)
		prevEnd = end
		window := runes[start:end]
		for i := 1; i < len(window)-1; i++ {
			r := window[i]
			if !isLetter(window[i-1]) || !isLetter(window[i+1]) {
				continue
			}
			switch r {
			case '!', '"', '#', '$':
				return true
			case '2', '7', '9', '/':
				suspiciousCount++
				if suspiciousCount >= 2 {
					return true
				}
			}
		}
	}
	return false
}

func pdfPageCount(ctx context.Context, pdfPath string) int {
	out, err := exec.CommandContext(ctx, "pdfinfo", pdfPath).Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "Pages:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Pages:")))
			if err == nil {
				return n
			}
		}
	}
	return 0
}

func (p *DocumentProcessor) AnalyzePDF(ctx context.Context, pdfPath string, pageFrom, pageTo int, logf func(string, ...any)) (*ClusterResult, error) {
	if _, err := exec.LookPath("tesseract"); err != nil {
		return nil, fmt.Errorf("tesseract not available")
	}

	pageCount := pdfPageCount(ctx, pdfPath)
	if pageCount == 0 {
		return nil, fmt.Errorf("could not determine page count")
	}

	rangeStart := 1
	rangeEnd := pageCount
	if pageFrom > 0 && pageFrom <= pageCount {
		rangeStart = pageFrom
	}
	if pageTo > 0 && pageTo <= pageCount {
		rangeEnd = pageTo
	}
	rangeLen := rangeEnd - rangeStart + 1
	if rangeLen <= 0 {
		return nil, fmt.Errorf("invalid page range %d–%d", pageFrom, pageTo)
	}

	if p.HasUsableTextLayer(ctx, pdfPath, rangeStart, rangeEnd) {
		logf("Analyze: PDF has a usable text layer, skipping OCR analysis")
		return &ClusterResult{
			Clusters:     nil,
			PageCount:    pageCount,
			SampledPages: 0,
			Fingerprint:  "",
			TextLayer:    true,
		}, nil
	}

	const maxSamplePages = 20
	samplePages := pickSamplePages(rangeLen, maxSamplePages)
	for i := range samplePages {
		samplePages[i] += rangeStart - 1
	}
	logf("Analyzing %d sample pages from range %d–%d (total %d)", len(samplePages), rangeStart, rangeEnd, pageCount)

	tmpDir, err := os.MkdirTemp("", "pdf_analyze_*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	langs := p.OCRLanguages
	if len(langs) == 0 {
		langs = []string{"eng"}
	}

	type analyzePageResult struct {
		obs     []ocrObs
		pageNum int
	}
	results := make([]analyzePageResult, len(samplePages))
	var wg sync.WaitGroup
	sem := p.ocrSem

	for idx, pg := range samplePages {
		wg.Add(1)
		go func(i, pageNum int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			imgPrefix := filepath.Join(tmpDir, fmt.Sprintf("p%d", pageNum))
			cmd := exec.CommandContext(ctx, "pdftoppm", "-r", "150", "-png",
				"-f", strconv.Itoa(pageNum), "-l", strconv.Itoa(pageNum), "-singlefile",
				pdfPath, imgPrefix)
			if out, err := cmd.CombinedOutput(); err != nil {
				logf("Analyze: render page %d failed: %s", pageNum, string(out))
				return
			}
			imgPath := imgPrefix + ".png"
			defer os.Remove(imgPath)
			if _, err := os.Stat(imgPath); err != nil {
				return
			}

			for _, lang := range langs {
				vr := runOCR(ctx, imgPath, lang)
				if len(vr.Obs) > 0 {
					results[i] = analyzePageResult{obs: vr.Obs, pageNum: pageNum}
					logf("Analyze: page %d → %d observations", pageNum, len(vr.Obs))
					return
				}
			}
		}(idx, pg)
	}
	wg.Wait()

	var allObs [][]ocrObs
	var obsPageNums []int
	for _, r := range results {
		if len(r.obs) > 0 {
			allObs = append(allObs, r.obs)
			obsPageNums = append(obsPageNums, r.pageNum)
		}
	}

	if len(allObs) == 0 {
		return nil, fmt.Errorf("no observations from sampled pages")
	}

	var totalObs int
	var minH, maxH float64
	for _, pageObs := range allObs {
		for _, o := range pageObs {
			if o.H <= 0 {
				continue
			}
			totalObs++
			if minH == 0 || o.H < minH {
				minH = o.H
			}
			if o.H > maxH {
				maxH = o.H
			}
		}
	}
	logf("Analyze: %d total obs, H range [%.4f – %.4f], ratio %.1fx", totalObs, minH, maxH, maxH/minH)

	result := ClusterObservations(allObs, obsPageNums)
	result.PageCount = pageCount
	logf("Analyze: %d clusters detected", len(result.Clusters))
	for _, c := range result.Clusters {
		logf("  Cluster %d (%s): %d lines, avgH=%.4f [%.4f–%.4f]", c.ID, c.RelativeSize, c.LineCount, c.AvgH, c.MinH, c.MaxH)
	}
	return &result, nil
}

func pickSamplePages(total, n int) []int {
	if total <= n {
		pages := make([]int, total)
		for i := range pages {
			pages[i] = i + 1
		}
		return pages
	}
	pages := make([]int, n)
	for i := range n {
		pages[i] = 1 + i*(total-1)/(n-1)
	}
	seen := map[int]bool{}
	var unique []int
	for _, p := range pages {
		if !seen[p] {
			seen[p] = true
			unique = append(unique, p)
		}
	}
	return unique
}

func (p *DocumentProcessor) extractPDFTextOCR(ctx context.Context, pdfPath string, opts ProcessOptions, logf func(string, ...any)) (string, []PDFImage, int) {
	pageCount := pdfPageCount(ctx, pdfPath)
	if pageCount == 0 {
		return "", nil, 0
	}

	tmpDir, err := os.MkdirTemp("", "pdf_ocr_*")
	if err != nil {
		errors.LogError(err, "extractPDFTextOCR: failed to create temp dir")
		return "", nil, 0
	}
	defer os.RemoveAll(tmpDir)

	firstPage := 1
	lastPage := pageCount
	if opts.PageFrom > 0 {
		firstPage = min(opts.PageFrom, pageCount)
	}
	if opts.PageTo > 0 && opts.PageTo <= pageCount {
		lastPage = opts.PageTo
	}
	if firstPage > lastPage {
		logf("Invalid page range %d–%d (PDF has %d pages)", firstPage, lastPage, pageCount)
		return "", nil, 0
	}
	actualPages := lastPage - firstPage + 1
	renderDPI := "300"
	if len(opts.IncludeClusters) > 0 {
		renderDPI = "150"
	}
	logf("Rendering %d pages (%d–%d) at %s dpi…", actualPages, firstPage, lastPage, renderDPI)
	batchCmd := exec.CommandContext(ctx, "pdftoppm", "-r", renderDPI, "-png",
		"-f", strconv.Itoa(firstPage), "-l", strconv.Itoa(lastPage),
		pdfPath, filepath.Join(tmpDir, "page"))
	if out, err := batchCmd.CombinedOutput(); err != nil {
		errors.LogError(err, "extractPDFTextOCR: batch pdftoppm failed: %s", string(out))
		return "", nil, 0
	}

	ocrSem := p.ocrSem

	type pageResult struct {
		text string
		figs []PDFImage
	}
	results := make([]pageResult, actualPages)
	var wg sync.WaitGroup

	// pdftoppm zero-pads page numbers to the digit count of the last page.
	padWidth := len(strconv.Itoa(pageCount))

	for i := range actualPages {
		wg.Add(1)
		go func(page int) {
			defer wg.Done()
			pdfPage := firstPage + page
			select {
			case ocrSem <- struct{}{}:
			case <-ctx.Done():
				logf("OCR page %d/%d: cancelled (%v)", pdfPage, lastPage, ctx.Err())
				return
			}
			defer func() { <-ocrSem }()

			imgPath := filepath.Join(tmpDir, fmt.Sprintf("page-%0*d.png", padWidth, pdfPage))
			if _, statErr := os.Stat(imgPath); statErr != nil {
				logf("OCR page %d/%d: rendered image not found", pdfPage, lastPage)
				return
			}

			usedLang := "none"
			var pageText string
			var pageFigs []PDFImage

			ocrStart := time.Now()

			for _, lang := range p.OCRLanguages {
				vr := runOCR(ctx, imgPath, lang)
				if vr.Text == "" {
					continue
				}
				usedLang = "tesseract:" + lang
				pageText = vr.Text
				if len(opts.IncludeClusters) > 0 && len(opts.ClusterDefs) > 0 {
					pageText, _ = FilterObsByCluster(pageText, vr.Obs, opts.IncludeClusters, opts.ClusterDefs)
				} else if opts.StripCaptions {
					pageText = filterSmallFontText(pageText, vr.Obs)
				}
				pageFigs = cropFigures(imgPath, vr.Obs, pdfPage)
				if len(pageFigs) > 0 {
					logf("OCR page %d/%d engine=%s figures=%d", pdfPage, lastPage, usedLang, len(pageFigs))
				} else {
					logf("OCR page %d/%d engine=%s", pdfPage, lastPage, usedLang)
				}
				break
			}
			if pageText == "" {
				logf("OCR page %d/%d engine=%s", pdfPage, lastPage, usedLang)
			}

			metrics.RecordOCRCall()
			metrics.RecordOCRProcessing(time.Since(ocrStart).Seconds())
			results[page] = pageResult{text: pageText, figs: pageFigs}
		}(i)
	}
	wg.Wait()

	var allText strings.Builder
	var allFigs []PDFImage
	for _, r := range results {
		allText.WriteString(r.text)
		allText.WriteString("\f")
		allFigs = append(allFigs, r.figs...)
	}
	return allText.String(), allFigs, actualPages
}

func (p *DocumentProcessor) processFootnotes(text string, opts ProcessOptions) string {
	// Without form feeds footnotes can't be told apart from body text.
	if !strings.Contains(text, "\f") {
		return text
	}
	pages := strings.Split(text, "\f")

	var headers, footers map[string]bool
	if opts.StripHeaders && len(pages) > 2 {
		headers, footers = detectRepeatingHeadersFooters(pages[1:])
	}

	processed := make([]string, 0, len(pages))
	for i, page := range pages {
		if i > 0 && opts.StripHeaders {
			page = stripDetectedHeaders(page, headers, footers)
		}
		if opts.StripFootnotes {
			page = p.processPageFootnotes(page)
		}
		if opts.StripCaptions {
			page = stripLifelineNotes(page)
		}
		processed = append(processed, page)
	}
	return strings.Join(processed, "\f")
}

var pageNumOnlyRe = regexp.MustCompile(`^\d+$`)

func detectRepeatingHeadersFooters(pages []string) (headers, footers map[string]bool) {
	const maxTopBlocks = 5
	const maxBottomBlocks = 3
	const minPages = 3

	topCounts := map[string]int{}
	bottomCounts := map[string]int{}

	for _, page := range pages {
		blocks := nonEmptyBlocks(page)
		if len(blocks) == 0 {
			continue
		}

		topLimit := maxTopBlocks
		if topLimit > len(blocks) {
			topLimit = len(blocks)
		}
		seen := map[string]bool{}
		for _, b := range blocks[:topLimit] {
			norm := strings.TrimSpace(b)
			if norm == "" || pageNumOnlyRe.MatchString(norm) {
				continue
			}
			if !seen[norm] {
				topCounts[norm]++
				seen[norm] = true
			}
		}

		bottomLimit := maxBottomBlocks
		if bottomLimit > len(blocks) {
			bottomLimit = len(blocks)
		}
		seen = map[string]bool{}
		for _, b := range blocks[len(blocks)-bottomLimit:] {
			norm := strings.TrimSpace(b)
			if norm == "" || pageNumOnlyRe.MatchString(norm) {
				continue
			}
			if !seen[norm] {
				bottomCounts[norm]++
				seen[norm] = true
			}
		}
	}

	threshold := len(pages) * 30 / 100
	if threshold < minPages {
		threshold = minPages
	}

	headers = map[string]bool{}
	for text, count := range topCounts {
		if count >= threshold {
			headers[text] = true
		}
	}
	footers = map[string]bool{}
	for text, count := range bottomCounts {
		if count >= threshold {
			footers[text] = true
		}
	}
	return headers, footers
}

func nonEmptyBlocks(page string) []string {
	var blocks []string
	if strings.Contains(page, "\n\n") {
		for _, b := range strings.Split(page, "\n\n") {
			if strings.TrimSpace(b) != "" {
				blocks = append(blocks, strings.TrimSpace(b))
			}
		}
	} else {
		for _, l := range strings.Split(page, "\n") {
			if strings.TrimSpace(l) != "" {
				blocks = append(blocks, strings.TrimSpace(l))
			}
		}
	}
	return blocks
}

func stripDetectedHeaders(page string, headers, footers map[string]bool) string {
	blocks := nonEmptyBlocks(page)
	if len(blocks) == 0 {
		return page
	}

	sep := "\n"
	if strings.Contains(page, "\n\n") {
		sep = "\n\n"
	}

	start := 0
	for start < len(blocks) {
		b := blocks[start]
		if pageNumOnlyRe.MatchString(b) || headers[b] {
			start++
			continue
		}
		break
	}

	end := len(blocks)
	for end > start {
		b := blocks[end-1]
		if pageNumOnlyRe.MatchString(b) || footers[b] {
			end--
			continue
		}
		break
	}

	if start == 0 && end == len(blocks) {
		return page
	}
	return strings.Join(blocks[start:end], sep)
}

func (p *DocumentProcessor) processPageFootnotes(text string) string {
	lines := strings.Split(text, "\n")
	total := len(lines)

	footnoteScanStart := (total * 7) / 10
	if footnoteScanStart < 5 {
		return text
	}

	for i, line := range lines {
		if i < footnoteScanStart {
			continue
		}
		trimmed := strings.TrimSpace(line)
		m := footnoteMarkerRe.FindStringSubmatch(trimmed)
		if m != nil && hasFootnoteReference(lines[:i], m[1]) {
			return strings.Join(lines[:i], "\n")
		}
	}
	return text
}

type EPUBGenerator struct {
	MaxWordsPerChapter int
}

type EPUBChapter struct {
	Title   string
	Content string
	Images  []PDFImage
}

type EPUBResult struct {
	Title        string
	Author       string
	Language     string
	Chapters     []EPUBChapter
	ProcessingMs int64
}

func NewEPUBGenerator(maxWordsPerChapter int) *EPUBGenerator {
	if maxWordsPerChapter <= 0 {
		maxWordsPerChapter = 1500
	}
	return &EPUBGenerator{MaxWordsPerChapter: maxWordsPerChapter}
}

func (g *EPUBGenerator) GenerateFromText(text string, images []PDFImage, totalPages int, title, author, language string) (*EPUBResult, error) {
	start := time.Now()

	chapters := g.splitIntoChapters(text)
	if len(images) > 0 && len(chapters) > 0 {
		assignImagesToChapters(chapters, images, totalPages)
	}

	if language == "" {
		language = "en"
	}

	return &EPUBResult{
		Title:        title,
		Author:       author,
		Language:     language,
		Chapters:     chapters,
		ProcessingMs: time.Since(start).Milliseconds(),
	}, nil
}

func assignImagesToChapters(chapters []EPUBChapter, images []PDFImage, totalPages int) {
	n := len(chapters)
	if totalPages <= 0 {
		errors.LogWarn("assignImagesToChapters: totalPages=%d, all %d images will be assigned to first chapter", totalPages, len(images))
		totalPages = 1
	}
	for i, img := range images {
		idx := int((int64(img.PageNum) - 1) * int64(n) / int64(totalPages))
		if idx < 0 {
			idx = 0
		} else if idx >= n {
			idx = n - 1
		}
		chapters[idx].Images = append(chapters[idx].Images, images[i])
	}
}

var numberedLineRe = regexp.MustCompile(`^(\D{0,20}?)(\d{1,3}|[IVXLCDM]{1,8})(\D{0,20})$`)

// Page and chapter numbers often share a shape, so runs hitting most pages are dropped.
type numberedHit struct{ line, n int }

func detectNumberedHeadings(lines []string, pageCount int) (headings, noise map[int]bool) {
	byShape := map[string][]numberedHit{}
	for i, line := range lines {
		m := numberedLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		n := parseChapterNumber(m[2])
		if n <= 0 {
			continue
		}
		shape := strings.ToLower(m[1]) + "#" + strings.ToLower(m[3])
		byShape[shape] = append(byShape[shape], numberedHit{line: i, n: n})
	}
	const minChapters = 3
	var best []int
	noise = map[int]bool{}
	for shape, hits := range byShape {
		hits = dropContentsListings(hits, lines, noise)
		byShape[shape] = hits
		for len(hits) >= minChapters {
			var run []int
			var rest []numberedHit
			for _, h := range hits {
				if h.n == len(run)+1 {
					run = append(run, h.line)
				} else {
					rest = append(rest, h)
				}
			}
			if 2*len(run) > pageCount && pageCount > 2*minChapters {
				for _, l := range run {
					noise[l] = true
				}
				hits = rest
				continue
			}
			if len(run) >= minChapters && (len(run) > len(best) || len(run) == len(best) && run[0] < best[0]) {
				best = run
			}
			break
		}
	}
	headings = make(map[int]bool, len(best))
	for _, l := range best {
		headings[l] = true
	}
	return headings, noise
}

// A contents page lists its numbers on consecutive lines; real headings have text between them.
func dropContentsListings(hits []numberedHit, lines []string, noise map[int]bool) []numberedHit {
	const minListing = 3
	var kept []numberedHit
	for i := 0; i < len(hits); {
		end := i + 1
		for end < len(hits) && hits[end].n == hits[end-1].n+1 && onlyBlankBetween(lines, hits[end-1].line, hits[end].line) {
			end++
		}
		if end-i < minListing {
			kept = append(kept, hits[i:end]...)
			i = end
			continue
		}
		for _, h := range hits[i:end] {
			noise[h.line] = true
		}
		if title := previousNonBlank(lines, hits[i].line); title >= 0 && isListingTitle(lines[title]) {
			noise[title] = true
		}
		i = end
	}
	return kept
}

func onlyBlankBetween(lines []string, from, to int) bool {
	for _, l := range lines[from+1 : to] {
		if strings.TrimSpace(l) != "" {
			return false
		}
	}
	return true
}

func previousNonBlank(lines []string, from int) int {
	for i := from - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return i
		}
	}
	return -1
}

func isListingTitle(line string) bool {
	const maxTitleRunes = 40
	t := strings.TrimSpace(line)
	return len([]rune(t)) <= maxTitleRunes && !endsSentence(t)
}

func endsSentence(s string) bool {
	r := []rune(s)
	return len(r) > 0 && strings.ContainsRune(".!?…:\"”'»", r[len(r)-1])
}

func startsLowercase(s string) bool {
	r := []rune(s)
	return len(r) > 0 && unicode.IsLower(r[0])
}

type bookLine struct {
	text    string
	heading bool
}

func prepareBookLines(text string) []bookLine {
	pageCount := strings.Count(text, "\f") + 1
	lines := strings.Split(strings.ReplaceAll(text, "\f", "\n\f\n"), "\n")
	numbered, noise := detectNumberedHeadings(lines, pageCount)

	out := make([]bookLine, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		if noise[i] {
			continue
		}
		if lines[i] != "\f" {
			out = append(out, bookLine{text: lines[i], heading: numbered[i]})
			continue
		}
		for len(out) > 0 && strings.TrimSpace(out[len(out)-1].text) == "" {
			out = out[:len(out)-1]
		}
		next := i + 1
		for next < len(lines) && (noise[next] || strings.TrimSpace(lines[next]) == "") {
			next++
		}
		i = next - 1
		if len(out) == 0 || next == len(lines) {
			continue
		}
		prev := strings.TrimSpace(out[len(out)-1].text)
		if endsSentence(prev) && !startsLowercase(strings.TrimSpace(lines[next])) {
			out = append(out, bookLine{text: "", heading: false})
		}
	}
	return out
}

func parseChapterNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	values := map[rune]int{'I': 1, 'V': 5, 'X': 10, 'L': 50, 'C': 100, 'D': 500, 'M': 1000}
	total, prev := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		v := values[rune(s[i])]
		if v < prev {
			total -= v
		} else {
			total += v
			prev = v
		}
	}
	return total
}

func isHeadingCandidate(s string) bool {
	if len(s) == 0 {
		return false
	}
	r := []rune(s)
	first := r[0]
	return (first >= 'A' && first <= 'Z') ||
		(first >= 'А' && first <= 'Я') ||
		(first >= 0x00C0 && first <= 0x024F) ||
		(first >= '0' && first <= '9')
}

// Keywords need digits or Roman numerals after them so "Glava mu je..." doesn't match.
var chapterHeadingRe = regexp.MustCompile(
	`^(?i:glava|poglavlje|deo|dio|chapter|part)\s+(?:\d+|[IVXLCDM]{1,8})(?:\s+.{0,40})?$` +
		`|^[IVXLCDM]{1,8}\.?\s*$` +
		`|^(?:UVOD|PREDGOVOR|POGOVOR|EPILOG|PROLOG|INTRODUCTION|CONCLUSION|APPENDIX` +
		`|DIO PRVI|DIO DRUGI|DIO TRE[ĆC]I|PRVI DEO|DRUGI DEO|TRE[ĆC]I DEO)\s*$`,
)

func (g *EPUBGenerator) splitIntoChapters(text string) []EPUBChapter {
	if chapters := g.splitOnHeadings(text); len(chapters) > 1 {
		return chapters
	}
	bookLines := prepareBookLines(text)
	plain := make([]string, len(bookLines))
	for i, bl := range bookLines {
		plain[i] = bl.text
	}
	return g.splitByWordCount(strings.Join(plain, "\n"))
}

func (g *EPUBGenerator) splitOnHeadings(text string) []EPUBChapter {
	var chapters []EPUBChapter
	var currentTitle string
	var currentContent strings.Builder

	currentContent.Grow(len(text) / 4)

	for _, bl := range prepareBookLines(text) {
		line := bl.text
		trimmed := strings.TrimSpace(line)
		if bl.heading || len(trimmed) > 0 && len(trimmed) <= 80 && isHeadingCandidate(trimmed) && chapterHeadingRe.MatchString(trimmed) {
			if strings.TrimSpace(currentContent.String()) != "" {
				title := currentTitle
				if title == "" {
					title = "Početak"
				}
				chapters = append(chapters, EPUBChapter{
					Title:   title,
					Content: strings.TrimSpace(currentContent.String()),
					Images:  nil,
				})
				currentContent.Reset()
			}
			currentTitle = trimmed
		} else {
			currentContent.WriteString(line)
			currentContent.WriteString("\n")
		}
	}

	if strings.TrimSpace(currentContent.String()) != "" {
		title := currentTitle
		if title == "" {
			title = "Sadržaj"
		}
		chapters = append(chapters, EPUBChapter{
			Title:   title,
			Content: strings.TrimSpace(currentContent.String()),
			Images:  nil,
		})
	}

	return chapters
}

func (g *EPUBGenerator) splitByWordCount(text string) []EPUBChapter {
	var chapters []EPUBChapter
	paragraphs := strings.Split(text, "\n\n")
	var current strings.Builder
	current.Grow(g.MaxWordsPerChapter * 6)
	chapterCount := 1
	wordCount := 0

	for _, para := range paragraphs {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		current.WriteString(para)
		current.WriteString("\n\n")
		wordCount += len(strings.Fields(para))
		if wordCount >= g.MaxWordsPerChapter {
			chapters = append(chapters, EPUBChapter{
				Title:   strconv.Itoa(chapterCount),
				Content: strings.TrimSpace(current.String()),
				Images:  nil,
			})
			chapterCount++
			current.Reset()
			wordCount = 0
		}
	}
	if current.Len() > 0 {
		chapters = append(chapters, EPUBChapter{
			Title:   strconv.Itoa(chapterCount),
			Content: strings.TrimSpace(current.String()),
			Images:  nil,
		})
	}
	return chapters
}
