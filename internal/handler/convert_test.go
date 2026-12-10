package handler

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"testing"
)

type sseEvent struct {
	Type        string `json:"type"`
	Message     string `json:"message"`
	DownloadURL string `json:"download_url"`
	Chapters    int    `json:"chapters"`
}

type conversion struct {
	logs  []string
	done  sseEvent
	files map[string][]byte
	order []*zip.File
}

func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

func multipartPDF(t *testing.T, pdfPath string, fields map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	data, err := os.ReadFile(pdfPath)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", path.Base(pdfPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, mw.FormDataContentType()
}

func convert(t *testing.T, h *WebHandler, pdfPath string) conversion {
	t.Helper()
	body, contentType := multipartPDF(t, pdfPath, map[string]string{
		"smart_ocr": "true", "strip_headers": "true", "strip_footnotes": "true",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/upload", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var c conversion
	for _, frame := range strings.Split(rec.Body.String(), "\n\n") {
		frame = strings.TrimPrefix(strings.TrimSpace(frame), "data: ")
		if frame == "" {
			continue
		}
		var ev sseEvent
		if err := json.Unmarshal([]byte(frame), &ev); err != nil {
			t.Fatalf("bad SSE frame %q: %v", frame, err)
		}
		switch ev.Type {
		case "log":
			c.logs = append(c.logs, ev.Message)
		case "error":
			t.Fatalf("conversion failed: %s\nlogs: %v", ev.Message, c.logs)
		case "done":
			c.done = ev
		}
	}
	if c.done.DownloadURL == "" {
		t.Fatalf("no done event; logs: %v", c.logs)
	}

	dl := httptest.NewRecorder()
	h.ServeHTTP(dl, httptest.NewRequest(http.MethodGet, c.done.DownloadURL, nil))
	if dl.Code != http.StatusOK {
		t.Fatalf("download status %d", dl.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(dl.Body.Bytes()), int64(dl.Body.Len()))
	if err != nil {
		t.Fatalf("EPUB is not a zip: %v", err)
	}
	c.order = zr.File
	c.files = map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		c.files[f.Name] = b
	}
	return c
}

func (c conversion) usedOCR() bool {
	for _, l := range c.logs {
		if strings.HasPrefix(l, "OCR complete") {
			return true
		}
	}
	return false
}

func (c conversion) chapterTexts(t *testing.T) []string {
	t.Helper()
	var texts []string
	for i := 1; ; i++ {
		b, ok := c.files["OEBPS/chapter"+strconv.Itoa(i)+".xhtml"]
		if !ok {
			return texts
		}
		texts = append(texts, xmlText(t, b))
	}
}

func xmlText(t *testing.T, b []byte) string {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(b))
	dec.Strict = true
	dec.Entity = xml.HTMLEntity
	var sb strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return sb.String()
		}
		if err != nil {
			t.Fatalf("invalid XML: %v", err)
		}
		if cd, ok := tok.(xml.CharData); ok {
			sb.Write(cd)
		}
	}
}

func assertValidEPUB(t *testing.T, c conversion) {
	t.Helper()
	first := c.order[0]
	if first.Name != "mimetype" || first.Method != zip.Store || string(c.files["mimetype"]) != "application/epub+zip" {
		t.Fatalf("first entry must be uncompressed mimetype, got %q (method %d)", first.Name, first.Method)
	}
	if !bytes.Contains(c.files["META-INF/container.xml"], []byte(`full-path="OEBPS/content.opf"`)) {
		t.Fatal("container.xml does not point to OEBPS/content.opf")
	}

	var opf struct {
		Items []struct {
			Href string `xml:"href,attr"`
		} `xml:"manifest>item"`
		Spine []struct {
			IDRef string `xml:"idref,attr"`
		} `xml:"spine>itemref"`
	}
	if err := xml.Unmarshal(c.files["OEBPS/content.opf"], &opf); err != nil {
		t.Fatalf("content.opf: %v", err)
	}
	listed := map[string]bool{}
	for _, it := range opf.Items {
		listed["OEBPS/"+it.Href] = true
		if _, ok := c.files["OEBPS/"+it.Href]; !ok {
			t.Errorf("manifest lists missing file %s", it.Href)
		}
	}
	for name, data := range c.files {
		if !strings.HasPrefix(name, "OEBPS/") || name == "OEBPS/content.opf" {
			continue
		}
		if !listed[name] {
			t.Errorf("%s is in the EPUB but not in the manifest", name)
		}
		if strings.HasSuffix(name, ".xhtml") || strings.HasSuffix(name, ".ncx") {
			xmlText(t, data)
		}
	}
	if len(opf.Spine) != c.done.Chapters {
		t.Errorf("spine has %d items, done event reports %d chapters", len(opf.Spine), c.done.Chapters)
	}
}

func TestConvertTextPDF(t *testing.T) {
	requireTools(t, "pdftotext", "pdffonts", "pdfinfo", "pdfimages")
	c := convert(t, newTestWebHandler(t), "testdata/book_text.pdf")

	assertValidEPUB(t, c)
	if c.usedOCR() {
		t.Errorf("PDF with a text layer went through OCR; logs: %v", c.logs)
	}
	chapters := c.chapterTexts(t)
	if len(chapters) != 3 {
		t.Fatalf("got %d chapters, want 3 (page numbers interleave with chapter numbers)", len(chapters))
	}
	starts := []string{"Čovjek je šutio. Đurđa je žurila kući", "Sljedećeg jutra Ivan", "Na kraju su svi otišli"}
	for i, want := range starts {
		if !strings.Contains(chapters[i], want) {
			t.Errorf("chapter %d does not contain %q:\n%s", i+1, want, chapters[i])
		}
	}
	if strings.Contains(chapters[0], "Ivan") || strings.Contains(chapters[1], "Na kraju") {
		t.Error("chapter boundaries are off")
	}

	if !strings.Contains(chapters[0], "u kući nema nikoga, pa je polako izašla") {
		t.Errorf("sentence split by a page break was not rejoined:\n%s", chapters[0])
	}
	if !strings.Contains(chapters[1], "staru drvenu preslicu i zatvorio") {
		t.Errorf("word hyphenated across a page break was not rejoined:\n%s", chapters[1])
	}
	last := strings.TrimSpace(chapters[2])
	if !strings.HasSuffix(last, "tiha.") {
		t.Errorf("book must end with its last sentence, not the PDF's table of contents: ...%q", last[max(0, len(last)-40):])
	}
	for i, ch := range chapters {
		for _, line := range strings.Split(ch, "\n") {
			trimmed := strings.TrimSpace(line)
			if _, err := strconv.Atoi(trimmed); err == nil && trimmed != strconv.Itoa(i+1) {
				t.Errorf("chapter %d contains a bare number line %q", i+1, line)
			}
		}
	}
}

func TestConvertScannedPDF(t *testing.T) {
	requireTools(t, "pdftotext", "pdffonts", "pdfinfo", "pdfimages", "pdftoppm", "tesseract")
	c := convert(t, newTestWebHandler(t), "testdata/book_scan.pdf")

	assertValidEPUB(t, c)
	if !c.usedOCR() {
		t.Fatalf("image-only PDF was not OCR'd; logs: %v", c.logs)
	}
	text := strings.Join(c.chapterTexts(t), "\n")
	for _, word := range []string{"jutra", "Ivan", "prozor"} {
		if !strings.Contains(text, word) {
			t.Errorf("OCR text lacks %q:\n%s", word, text)
		}
	}
}

func analyze(t *testing.T, pdfPath string) analyzeResponse {
	t.Helper()
	body, contentType := multipartPDF(t, pdfPath, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/analyze", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	newTestWebHandler(t).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("analyze status %d: %s", rec.Code, rec.Body.String())
	}
	var resp analyzeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestAnalyzeSkipsPDFWithTextLayer(t *testing.T) {
	requireTools(t, "pdftotext", "pdffonts", "pdfinfo", "pdfimages", "tesseract")
	resp := analyze(t, "testdata/book_text.pdf")
	if !resp.TextLayer || len(resp.Clusters) != 0 {
		t.Errorf("want text_layer=true and no clusters, got text_layer=%v clusters=%d", resp.TextLayer, len(resp.Clusters))
	}
}

func TestAnalyzeClustersScannedPDF(t *testing.T) {
	requireTools(t, "pdftotext", "pdffonts", "pdfinfo", "pdfimages", "pdftoppm", "tesseract")
	resp := analyze(t, "testdata/book_scan.pdf")
	if resp.TextLayer || len(resp.Clusters) == 0 {
		t.Errorf("want text_layer=false and clusters, got text_layer=%v clusters=%d", resp.TextLayer, len(resp.Clusters))
	}
}
