package handler

import (
	"archive/zip"
	"context"
	crand "crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/time/rate"

	"epublic8/internal/config"
	"epublic8/internal/errors"
	"epublic8/internal/handler/middleware"
	"epublic8/internal/metrics"
	"epublic8/internal/model"
	"epublic8/internal/tracing"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

const ProcessTimeout = 10 * time.Minute

var reHyphenBreak = regexp.MustCompile(`([a-z\x{00e0}-\x{024f}])-\n([a-z\x{00e0}-\x{024f}])`)

const uploadBurst = 10

type WebHandler struct {
	processor      *model.DocumentProcessor
	epubGenerator  *model.EPUBGenerator
	uploadDir      string
	persistentDir  bool
	templates      *template.Template
	securityCfg    config.SecurityConfig
	metricsCfg     config.MetricsConfig
	uploadLimiters sync.Map
	limiterStopCh  chan struct{}
	closeOnce      sync.Once
	authHandler    http.Handler
	profileStore   *model.ProfileStore
}

//go:embed templates
var templatesFS embed.FS

func loadTemplates() (*template.Template, error) {
	tmpl := template.New("upload")

	uploadTmpl, err := templatesFS.ReadFile("templates/upload.html")
	if err != nil {
		return nil, fmt.Errorf("failed to read upload template: %w", err)
	}

	tmpl, err = tmpl.Parse(string(uploadTmpl))
	if err != nil {
		return nil, fmt.Errorf("failed to parse upload template: %w", err)
	}

	return tmpl, nil
}

func NewWebHandler(processor *model.DocumentProcessor, outputDir string, securityCfg config.SecurityConfig, metricsCfg config.MetricsConfig, chapterWords int) (*WebHandler, error) {
	persistent := outputDir != ""
	if !persistent {
		var err error
		outputDir, err = os.MkdirTemp("", "uploads")
		if err != nil {
			return nil, fmt.Errorf("failed to create upload dir: %v", err)
		}
	} else if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create output dir %q: %v", outputDir, err)
	}

	tmpl, err := loadTemplates()
	if err != nil {
		return nil, fmt.Errorf("failed to load templates: %v", err)
	}

	epubGen := model.NewEPUBGenerator(chapterWords)

	var profileStore *model.ProfileStore
	if persistent {
		profileDir := filepath.Join(outputDir, "profiles")
		ps, psErr := model.NewProfileStore(profileDir)
		if psErr != nil {
			errors.LogWarn("profile store disabled: %v", psErr)
		} else {
			profileStore = ps
		}
	}

	h := &WebHandler{
		processor:      processor,
		epubGenerator:  epubGen,
		uploadDir:      outputDir,
		templates:      tmpl,
		persistentDir:  persistent,
		securityCfg:    securityCfg,
		metricsCfg:     metricsCfg,
		uploadLimiters: sync.Map{},
		limiterStopCh:  make(chan struct{}),
		closeOnce:      sync.Once{},
		authHandler:    nil,
		profileStore:   profileStore,
	}
	if securityCfg.BasicAuth != "" {
		h.authHandler = middleware.BasicAuth(&h.securityCfg, http.HandlerFunc(h.servePath))
	}
	go h.pruneLimiters()
	return h, nil
}

func (h *WebHandler) pruneLimiters() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-h.limiterStopCh:
			return
		case <-ticker.C:
			h.uploadLimiters.Range(func(k, v any) bool {
				// A full bucket means no uploads from this IP for a while.
				if v.(*rate.Limiter).Tokens() >= uploadBurst {
					h.uploadLimiters.Delete(k)
				}
				return true
			})
		}
	}
}

var protectedPaths = map[string]bool{
	"/api/upload":  true,
	"/api/analyze": true,
	"/download":    true,
}

func (h *WebHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(h.securityCfg.AllowedHosts) > 0 {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		allowed := false
		for _, ah := range h.securityCfg.AllowedHosts {
			if strings.EqualFold(host, ah) {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}

	path := r.URL.Path
	isProtected := protectedPaths[path]

	if isProtected && h.authHandler != nil {
		h.authHandler.ServeHTTP(w, r)
		return
	}

	h.servePath(w, r)
}

func (h *WebHandler) servePath(w http.ResponseWriter, r *http.Request) {
	if h.metricsCfg.Enabled && r.URL.Path == h.metricsCfg.Path {
		promhttp.Handler().ServeHTTP(w, r)
		return
	}

	switch r.URL.Path {
	case "/", "/upload":
		h.serveUploadPage(w, r)
	case "/api/upload":
		h.handleUpload(w, r)
	case "/api/analyze":
		h.handleAnalyze(w, r)
	case "/download":
		h.handleDownload(w, r)
	case "/health/live":
		h.handleLiveness(w, r)
	case "/health/ready":
		h.handleReadiness(w, r)
	case "/version":
		h.handleVersion(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *WebHandler) handleLiveness(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	//nolint:errcheck // simple response, ignore write error
	w.Write([]byte("OK"))
}

func (h *WebHandler) handleReadiness(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if err := h.checkUploadDir(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		//nolint:errcheck // JSON response, ignore write error
		json.NewEncoder(w).Encode(map[string]string{
			"status": "not ready",
			"error":  err.Error(),
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	//nolint:errcheck // JSON response, ignore write error
	json.NewEncoder(w).Encode(map[string]string{
		"status": "ready",
	})
}

func (h *WebHandler) checkUploadDir() error {
	testFile, err := os.CreateTemp(h.uploadDir, "healthcheck_*")
	if err != nil {
		return fmt.Errorf("upload dir not writable: %v", err)
	}
	name := testFile.Name()
	testFile.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("failed to cleanup test file: %v", err)
	}
	return nil
}

func (h *WebHandler) handleVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	info := map[string]interface{}{
		"version":   Version,
		"commit":    Commit,
		"buildTime": BuildTime,
		"goVersion": runtime.Version(),
	}

	//nolint:errcheck // JSON response, ignore write error
	json.NewEncoder(w).Encode(info)
}

func (h *WebHandler) serveUploadPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	if err := h.templates.Execute(w, nil); err != nil {
		errors.LogWarn("template execute error: %v", err)
	}
}

func (h *WebHandler) handleUpload(w http.ResponseWriter, r *http.Request) {
	ctx, span := tracing.StartSpan(r.Context(), "handleUpload",
		trace.WithAttributes(
			attribute.String("http.method", r.Method),
			attribute.String("http.url", r.URL.String()),
		),
	)
	defer span.End()

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ip := clientIP(r)
	limiterVal, ok := h.uploadLimiters.Load(ip)
	if !ok {
		limiterVal, _ = h.uploadLimiters.LoadOrStore(ip, rate.NewLimiter(rate.Every(6*time.Second), uploadBurst))
	}
	if !limiterVal.(*rate.Limiter).Allow() {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<30)

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	reqID, _ := randomHex(4) // empty ID on error is fine

	ctx = tracing.ContextWithCorrelationID(ctx, reqID)

	jsonStr := func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	}
	// OCR goroutines may still log after the handler returns; w must not be touched then.
	var sseMu sync.Mutex
	sseClosed := false
	defer func() {
		sseMu.Lock()
		sseClosed = true
		sseMu.Unlock()
	}()
	writeFrame := func(frame string) {
		sseMu.Lock()
		defer sseMu.Unlock()
		if sseClosed {
			return
		}
		fmt.Fprint(w, frame)
		flusher.Flush()
	}
	sendEvent := func(typ, payload string) {
		payload = strings.ReplaceAll(payload, "\r", " ")
		payload = strings.ReplaceAll(payload, "\n", " ")
		writeFrame(fmt.Sprintf("data: {\"type\":%s,\"message\":%s}\n\n", jsonStr(typ), jsonStr(payload)))
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		sendEvent("error", "No file uploaded")
		return
	}
	defer file.Close()

	tmpFile, err := os.CreateTemp("", "upload_*")
	if err != nil {
		sendEvent("error", "failed to create temporary file")
		return
	}
	uploadPath := tmpFile.Name()
	goroutineTookOwnership := false
	defer func() {
		if !goroutineTookOwnership {
			os.Remove(uploadPath)
		}
	}()
	if _, err := io.Copy(tmpFile, file); err != nil {
		tmpFile.Close()
		sendEvent("error", "Failed to read file")
		return
	}
	tmpFile.Close()

	fi, _ := os.Stat(uploadPath)
	var fileSizeKB float64
	if fi != nil {
		fileSizeKB = float64(fi.Size()) / 1024
	}

	mimeType := map[string]string{
		".pdf":  "application/pdf",
		".txt":  "text/plain",
		".md":   "text/markdown",
		".html": "text/html",
	}[strings.ToLower(filepath.Ext(header.Filename))]
	if mimeType == "" {
		sendEvent("error", fmt.Sprintf("unsupported file type %q — accepted: .pdf, .txt, .md, .html", filepath.Ext(header.Filename)))
		return
	}

	ctx, cancel := context.WithTimeout(ctx, ProcessTimeout)
	defer cancel()

	logf := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		log.Printf("[upload %s] %s", reqID, msg)
		select {
		case <-ctx.Done():
			return
		default:
			sendEvent("log", msg)
		}
	}

	logf("File: %q (%s, %.1f KB)", header.Filename, mimeType, fileSizeKB)

	type procResult struct {
		doc *model.ProcessResult
		err error
	}
	resCh := make(chan procResult, 1)
	pageFrom, _ := strconv.Atoi(r.FormValue("page_from"))
	pageTo, _ := strconv.Atoi(r.FormValue("page_to"))
	if pageFrom < 0 {
		pageFrom = 0
	}
	if pageTo < 0 {
		pageTo = 0
	}
	if pageFrom > 0 && pageTo > 0 && pageFrom > pageTo {
		sendEvent("error", "page_from must be ≤ page_to")
		return
	}
	var includeClusters []int
	var clusterDefs []model.FontCluster
	if raw := r.FormValue("include_clusters"); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			if id, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
				includeClusters = append(includeClusters, id)
			}
		}
	}
	if raw := r.FormValue("cluster_defs"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &clusterDefs)
	}

	opts := model.ProcessOptions{
		SmartOCR:        r.FormValue("smart_ocr") == "true",
		ForceOCR:        r.FormValue("force_ocr") == "true",
		StripHeaders:    r.FormValue("strip_headers") != "false",
		StripFootnotes:  r.FormValue("strip_footnotes") != "false",
		StripCaptions:   r.FormValue("strip_captions") == "true",
		IncludeClusters: includeClusters,
		ClusterDefs:     clusterDefs,
		TextOnly:        r.FormValue("text_only") == "true",
		PageFrom:        pageFrom,
		PageTo:          pageTo,
	}

	goroutineTookOwnership = true
	metrics.IncDocumentsInProgress()
	go func() {
		defer os.Remove(uploadPath)
		defer metrics.DecDocumentsInProgress()
		defer func() {
			if r := recover(); r != nil {
				resCh <- procResult{nil, fmt.Errorf("internal error: %v", r)}
			}
		}()
		doc, err := h.processor.ProcessDocumentFromPath(ctx, uploadPath, mimeType, opts, logf)
		resCh <- procResult{doc, err}
	}()

	var docResult *model.ProcessResult
	select {
	case <-ctx.Done():
		metrics.RecordDocumentProcessed(false)
		sendEvent("error", fmt.Sprintf("conversion timed out after %s", ProcessTimeout))
		return
	case res := <-resCh:
		if res.err != nil {
			metrics.RecordDocumentProcessed(false)
			logf("Processing error: %v", res.err)
			sendEvent("error", sanitizeErrorMessage(res.err.Error()))
			return
		}
		docResult = res.doc
	}

	logf("Extracted %d chars in %dms", len(docResult.ExtractedText), docResult.ProcessingMs)

	base := filepath.Base(header.Filename)
	title := strings.TrimSuffix(base, filepath.Ext(base))
	author := r.FormValue("author")
	if author == "" {
		author = "Unknown Author"
	} else if len([]rune(author)) > 200 {
		author = string([]rune(author)[:200])
	}
	epubResult, err := h.epubGenerator.GenerateFromText(docResult.ExtractedText, docResult.Images, docResult.PageCount, title, author, docResult.Language)
	if err != nil {
		metrics.RecordDocumentProcessed(false)
		logf("EPUB generation error: %v", err)
		sendEvent("error", sanitizeErrorMessage(err.Error()))
		return
	}
	logf("EPUB: %d chapters", len(epubResult.Chapters))

	randSuffix, err := randomHex(8)
	if err != nil {
		logf("Failed to generate filename: %v", err)
		sendEvent("error", "server error generating filename")
		return
	}
	filename := fmt.Sprintf("%s_%s.epub", sanitizeFilename(title), randSuffix)
	epubPath := filepath.Join(h.uploadDir, filename)
	if err := h.generateEPUBFile(epubResult, epubPath); err != nil {
		metrics.RecordDocumentProcessed(false)
		logf("EPUB file error: %v", err)
		if removeErr := os.Remove(epubPath); removeErr != nil && !os.IsNotExist(removeErr) {
			errors.LogWarn("failed to remove partial EPUB %s: %v", epubPath, removeErr)
		}
		sendEvent("error", sanitizeErrorMessage(err.Error()))
		return
	}

	fi, err = os.Stat(epubPath)
	if err != nil {
		logf("Failed to stat epub: %v", err)
		sendEvent("error", "Failed to save file")
		return
	}
	epubKB := float64(fi.Size()) / 1024
	logf("Done -> %s (%.1f KB)", filename, epubKB)
	type doneEvent struct {
		Type         string  `json:"type"`
		DownloadURL  string  `json:"download_url"`
		Filename     string  `json:"filename"`
		Chapters     int     `json:"chapters"`
		Chars        int     `json:"chars"`
		EpubKB       float64 `json:"epub_kb"`
		ProcessingMs int64   `json:"processing_ms"`
	}
	doneJSON, err := json.Marshal(doneEvent{
		Type:         "done",
		DownloadURL:  "/download?file=" + url.QueryEscape(filename),
		Filename:     filename,
		Chapters:     len(epubResult.Chapters),
		Chars:        len(docResult.ExtractedText),
		EpubKB:       epubKB,
		ProcessingMs: docResult.ProcessingMs,
	})
	if err != nil {
		logf("JSON marshal error: %v", err)
		sendEvent("error", "internal server error")
		return
	}
	metrics.RecordDocumentProcessed(true)

	if fp := r.FormValue("fingerprint"); fp != "" && h.profileStore != nil && len(includeClusters) > 0 {
		profile := model.Profile{
			Fingerprint: fp,
			Title:       filename,
			Clusters:    clusterDefs,
			SelectedIDs: includeClusters,
			CreatedAt:   time.Now(),
			LastUsedAt:  time.Now(),
		}
		if err := h.profileStore.Save(profile); err != nil {
			logf("Profile save failed: %v", err)
		} else {
			logf("Profile saved: %s", profile.Title)
		}
	}

	writeFrame(fmt.Sprintf("data: %s\n\n", doneJSON))
}

var tempPathRe = regexp.MustCompile(`(?:/tmp|/var/folders)/\S+`)

func sanitizeErrorMessage(msg string) string {
	return tempPathRe.ReplaceAllString(msg, "<redacted>")
}

// Assumes a trusted proxy that overwrites X-Forwarded-For; otherwise it can be spoofed.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if idx := strings.IndexByte(xff, ','); idx != -1 {
			return strings.TrimSpace(xff[:idx])
		}
		return strings.TrimSpace(xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		return r.RemoteAddr
	}
	return ip
}

func sanitizeFilename(name string) string {
	name = filepath.Base(name)
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	if s := b.String(); s != "" && s != "." {
		return s
	}
	return "document"
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (h *WebHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	filename := r.URL.Query().Get("file")
	if filename == "" {
		http.Error(w, "Missing filename", http.StatusBadRequest)
		return
	}

	validatedPath, err := h.validateDownloadPath(filename)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f, err := os.Open(validatedPath)
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	safeName := filepath.Base(validatedPath)
	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", safeName))
	http.ServeContent(w, r, safeName, fi.ModTime(), f)
}

func (h *WebHandler) validateDownloadPath(filename string) (string, error) {
	if strings.Contains(filename, "..") || filepath.IsAbs(filename) {
		return "", fmt.Errorf("invalid file")
	}

	safeName := filepath.Base(filename)

	if !strings.EqualFold(filepath.Ext(safeName), ".epub") {
		return "", fmt.Errorf("invalid file")
	}

	cleanPath := filepath.Clean(filepath.Join(h.uploadDir, safeName))
	cleanBase := filepath.Clean(h.uploadDir)
	if !strings.HasPrefix(cleanPath+string(filepath.Separator), cleanBase+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid file")
	}

	// Resolve both sides: /tmp is a symlink to /private/tmp on macOS.
	resolvedBase, err := filepath.EvalSymlinks(cleanBase)
	if err != nil {
		resolvedBase = cleanBase
	}
	resolvedPath, err := filepath.EvalSymlinks(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			// File doesn't exist; let os.Open produce the 404.
			return cleanPath, nil
		}
		return "", fmt.Errorf("invalid file")
	}
	if !strings.HasPrefix(resolvedPath+string(filepath.Separator), resolvedBase+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid file")
	}

	return resolvedPath, nil
}

// epubZip keeps the first write error and returns it from Close.
type epubZip struct {
	zw  *zip.Writer
	err error
}

func (z *epubZip) create(name string) io.Writer {
	if z.err != nil {
		return io.Discard
	}
	w, err := z.zw.Create(name)
	if err != nil {
		z.err = err
		return io.Discard
	}
	return w
}

func (z *epubZip) createHeader(h *zip.FileHeader) io.Writer {
	if z.err != nil {
		return io.Discard
	}
	w, err := z.zw.CreateHeader(h)
	if err != nil {
		z.err = err
		return io.Discard
	}
	return w
}

func (z *epubZip) write(name string, data []byte) {
	if z.err != nil {
		return
	}
	w, err := z.zw.Create(name)
	if err != nil {
		z.err = err
		return
	}
	if _, err := w.Write(data); err != nil {
		z.err = err
	}
}

func (z *epubZip) close() error {
	if z.err != nil {
		return z.err
	}
	return z.zw.Close()
}

func (h *WebHandler) generateEPUBFile(epubResult *model.EPUBResult, outPath string) (retErr error) {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && retErr == nil {
			retErr = cerr
		}
	}()
	z := &epubZip{zw: zip.NewWriter(f), err: nil}

	// mimetype must be the first entry and stored uncompressed per EPUB spec.
	fmt.Fprintf(z.createHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store}), "application/epub+zip")

	fmt.Fprintf(z.create("META-INF/container.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`)

	chapters := epubResult.Chapters

	var allImages []model.PDFImage
	for _, ch := range chapters {
		allImages = append(allImages, ch.Images...)
	}

	var manifest, spine, navMap strings.Builder
	manifest.WriteString("    <item id=\"ncx\" href=\"toc.ncx\" media-type=\"application/x-dtbncx+xml\"/>\n")
	for i, ch := range chapters {
		id := fmt.Sprintf("chapter%d", i+1)
		href := fmt.Sprintf("chapter%d.xhtml", i+1)
		fmt.Fprintf(&manifest, "    <item id=\"%s\" href=\"%s\" media-type=\"application/xhtml+xml\"/>\n", id, href)
		fmt.Fprintf(&spine, "    <itemref idref=\"%s\"/>\n", id)
		fmt.Fprintf(&navMap,
			"    <navPoint id=\"navpoint-%d\" playOrder=\"%d\">\n      <navLabel><text>%s</text></navLabel>\n      <content src=\"%s\"/>\n    </navPoint>\n",
			i+1, i+1, template.HTMLEscapeString(ch.Title), href)
	}
	for _, img := range allImages {
		fmt.Fprintf(&manifest, "    <item id=\"%s\" href=\"images/%s\" media-type=\"%s\"/>\n",
			strings.TrimSuffix(img.Name, filepath.Ext(img.Name)), img.Name, img.MimeType)
	}

	// crypto/rand practically never fails; nil UUID is the fallback.
	bookID := "00000000-0000-0000-0000-000000000000"
	if h, err := randomHex(16); err == nil {
		bookID = h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	fmt.Fprintf(z.create("OEBPS/content.opf"), `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" unique-identifier="bookid" version="2.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>%s</dc:title>
    <dc:creator>%s</dc:creator>
    <dc:language>%s</dc:language>
    <dc:identifier id="bookid">urn:uuid:%s</dc:identifier>
  </metadata>
  <manifest>
%s  </manifest>
  <spine toc="ncx">
%s  </spine>
</package>`,
		template.HTMLEscapeString(epubResult.Title),
		template.HTMLEscapeString(epubResult.Author),
		epubResult.Language,
		bookID,
		manifest.String(), spine.String())

	fmt.Fprintf(z.create("OEBPS/toc.ncx"), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE ncx PUBLIC "-//NISO//DTD ncx 2005-1//EN" "http://www.daisy.org/z3986/2005/ncx-2005-1.dtd">
<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">
  <head><meta name="dtb:uid" content="bookid"/></head>
  <navMap>
%s  </navMap>
</ncx>`, navMap.String())

	for _, img := range allImages {
		z.write("OEBPS/images/"+img.Name, img.Data)
	}

	for i, ch := range chapters {
		type figEntry struct {
			name          string
			widthFraction float64
		}
		figMap := make(map[int]figEntry)
		for _, img := range ch.Images {
			if img.FigNum > 0 {
				figMap[img.FigNum] = figEntry{img.Name, img.WidthFraction}
			}
		}

		bodyHTML := textToHTML(ch.Content)

		imgStyle := func(wf float64) string {
			if wf > 0 && wf < 0.99 {
				return fmt.Sprintf(` style="width:%.0f%%"`, wf*100)
			}
			return ""
		}

		type figInsertion struct {
			pos   int
			block string
		}
		var insertions []figInsertion
		for figNum, fe := range figMap {
			imgBlock := fmt.Sprintf(
				`<div class="fig"><img src="images/%s"%s alt="Fig. %d"/></div>`,
				template.HTMLEscapeString(fe.name), imgStyle(fe.widthFraction), figNum)

			candidates := []string{
				fmt.Sprintf("<p>Fig. %d ", figNum),
				fmt.Sprintf("<p>Fig. %d.", figNum),
				fmt.Sprintf("<p>Fig. %d<", figNum),
				fmt.Sprintf("<p>Fig %d ", figNum),
				fmt.Sprintf("<p>fig. %d ", figNum),
				fmt.Sprintf("Fig. %d ", figNum),
				fmt.Sprintf("Fig. %d.", figNum),
				fmt.Sprintf("Fig %d ", figNum),
			}
			for _, needle := range candidates {
				idx := strings.Index(bodyHTML, needle)
				if idx < 0 {
					continue
				}
				var pStart int
				if strings.HasPrefix(needle, "<p>") {
					pStart = idx
				} else {
					pStart = strings.LastIndex(bodyHTML[:idx], "<p>")
					if pStart < 0 {
						pStart = idx
					}
				}
				insertions = append(insertions, figInsertion{pStart, imgBlock})
				break
			}
		}
		sort.Slice(insertions, func(i, j int) bool {
			return insertions[i].pos < insertions[j].pos
		})
		var spliced strings.Builder
		spliced.Grow(len(bodyHTML))
		prev := 0
		for _, ins := range insertions {
			spliced.WriteString(bodyHTML[prev:ins.pos])
			spliced.WriteString(ins.block)
			prev = ins.pos
		}
		spliced.WriteString(bodyHTML[prev:])
		bodyHTML = spliced.String()

		var fallback strings.Builder
		for _, img := range ch.Images {
			style := imgStyle(img.WidthFraction)
			if img.FigNum == 0 {
				fmt.Fprintf(&fallback, `<div class="fig"><img src="images/%s"%s alt=""/></div>`,
					template.HTMLEscapeString(img.Name), style)
			} else if !strings.Contains(bodyHTML, "images/"+img.Name) {
				fmt.Fprintf(&fallback, `<div class="fig"><img src="images/%s"%s alt="Fig. %d"/></div>`,
					template.HTMLEscapeString(img.Name), style, img.FigNum)
			}
		}

		fmt.Fprintf(z.create(fmt.Sprintf("OEBPS/chapter%d.xhtml", i+1)),
			`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd">
<html xmlns="http://www.w3.org/1999/xhtml">
<head><title>%s</title><style type="text/css">div.fig{text-align:center;margin:1.5em 0;}img{max-width:100%%;height:auto;}</style></head>
<body>
<h2>%s</h2>
%s%s
</body>
</html>`, template.HTMLEscapeString(ch.Title), template.HTMLEscapeString(ch.Title),
			bodyHTML, fallback.String())
	}

	return z.close()
}

func textToHTML(text string) string {
	text = strings.ReplaceAll(text, "\u00ad\n", "") // soft hyphen
	text = reHyphenBreak.ReplaceAllString(text, "$1$2")

	lines := strings.Split(text, "\n")
	var paragraphs []string
	var current strings.Builder

	sentenceEnd := func(r rune) bool {
		return r == '.' || r == '?' || r == '!' || r == '"' || r == '\'' || r == '\u201d' || r == '»'
	}
	paraStart := func(s string) bool {
		if s == "" {
			return false
		}
		r := []rune(s)
		first := r[0]
		return first == '„' || first == '"' || first == '—' || first == '-' ||
			(first >= 'A' && first <= 'Z') ||
			(first >= 'А' && first <= 'Я') || // Cyrillic uppercase
			unicode.IsUpper(first)
	}

	var lastRune rune

	flush := func() {
		if s := strings.TrimSpace(current.String()); s != "" {
			paragraphs = append(paragraphs, s)
		}
		current.Reset()
		lastRune = 0
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if trimmed == "" {
			flush()
			continue
		}

		if current.Len() > 0 {
			if sentenceEnd(lastRune) && paraStart(trimmed) {
				flush()
			} else {
				current.WriteString(" ")
			}
		}
		current.WriteString(trimmed)
		runes := []rune(trimmed)
		lastRune = runes[len(runes)-1]
	}
	flush()

	// OCR text has no blank lines between paragraphs, so split overly long ones.
	paragraphs = splitLongParagraphs(paragraphs, 4)

	if len(paragraphs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range paragraphs {
		b.WriteString("<p>")
		b.WriteString(template.HTMLEscapeString(p))
		b.WriteString("</p>")
	}
	return b.String()
}

func splitLongParagraphs(paragraphs []string, maxSentences int) []string {
	out := make([]string, 0, len(paragraphs))
	for _, para := range paragraphs {
		out = append(out, splitAtSentenceBoundaries(para, maxSentences)...)
	}
	return out
}

const minParaLenToSplit = 350

func splitAtSentenceBoundaries(para string, maxSentences int) []string {
	if len(para) < minParaLenToSplit {
		return []string{para}
	}
	runes := []rune(para)
	n := len(runes)
	var result []string
	start := 0
	sentences := 0
	for i := 0; i < n; i++ {
		r := runes[i]
		if r == '.' || r == '?' || r == '!' {
			sentences++
			if sentences >= maxSentences && i+2 < n && runes[i+1] == ' ' && isUpperStart(runes[i+2]) {
				result = append(result, strings.TrimSpace(string(runes[start:i+1])))
				start = i + 2
				sentences = 0
			}
		}
	}
	if tail := strings.TrimSpace(string(runes[start:])); tail != "" {
		result = append(result, tail)
	}
	if len(result) == 0 {
		return []string{para}
	}
	return result
}

func isUpperStart(r rune) bool {
	return (r >= 'A' && r <= 'Z') ||
		(r >= 'А' && r <= 'Я') || // Cyrillic uppercase
		unicode.IsUpper(r) ||
		r == '"' || r == '„' || r == '—' || r == '-'
}

func (h *WebHandler) OutputDir() string { return h.uploadDir }

func (h *WebHandler) Close() error {
	h.closeOnce.Do(func() {
		close(h.limiterStopCh)
	})
	if !h.persistentDir {
		os.RemoveAll(h.uploadDir)
	}
	return nil
}
