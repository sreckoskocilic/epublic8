package model

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func newProcessor() *DocumentProcessor {
	return NewDocumentProcessor(0, nil)
}

func newGenerator() *EPUBGenerator {
	return NewEPUBGenerator(0)
}

// --- hasGarbledCEEncoding ---

func TestHasGarbledCEEncoding(t *testing.T) {
	p := newProcessor()

	cases := []struct {
		name string
		text string
		want bool
	}{
		{"clean latin", "Ovo je normalan tekst bez problema.", false},
		{"immediate signal !", `izme!u dva`, true},
		{"immediate signal \"", `dolaze"i`, true},
		{"digit 9 in word twice", "izme9u re9i", true},
		{"digit 9 in word once", "izme9u jedne", false},
		{"digit 2 in word twice", "dolaze2i i2du", true},
		{"digit at word boundary", "page 9 done", false},
		{"empty string", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.hasGarbledCEEncoding(tc.text); got != tc.want {
				t.Errorf("hasGarbledCEEncoding(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

// --- processPageFootnotes ---

func TestProcessPageFootnotesNoFootnotes(t *testing.T) {
	p := newProcessor()
	text := "First line.\nSecond line.\nThird line."
	got := p.processPageFootnotes(text)
	if got != text {
		t.Errorf("expected unchanged text, got %q", got)
	}
}

func TestProcessPageFootnotesStripsAtBottom(t *testing.T) {
	p := newProcessor()

	// Build a page where footnote marker "1" appears in the bottom 30%.
	var lines []string
	for i := 0; i < 18; i++ {
		lines = append(lines, "Body text on line.")
	}
	lines = append(lines, "Referenced text1 here.")
	lines = append(lines, "Another body line.")
	// Footnote marker + content at bottom (>70% through the page)
	lines = append(lines, "1")
	lines = append(lines, "This is footnote one")
	text := strings.Join(lines, "\n")

	got := p.processPageFootnotes(text)
	if strings.Contains(got, "This is footnote one") {
		t.Errorf("expected footnote section to be stripped, but it was present in output")
	}
	if !strings.Contains(got, "Body text on line.") {
		t.Errorf("expected body text to be preserved, got:\n%s", got)
	}
}

func TestProcessPageFootnotesKeepsChapterStartingLowOnPage(t *testing.T) {
	p := newProcessor()
	var lines []string
	for i := 0; i < 18; i++ {
		lines = append(lines, "Body text on line.")
	}
	lines = append(lines, "2", "Nijedan od njih nije znao ko je napisao pesmu.")
	got := p.processPageFootnotes(strings.Join(lines, "\n"))
	if !strings.Contains(got, "Nijedan od njih") {
		t.Errorf("chapter text under a low heading was deleted:\n%s", got)
	}
}

func TestProcessPageFootnotesKeepsNumberedLineWithoutReference(t *testing.T) {
	p := newProcessor()
	var lines []string
	for i := 0; i < 18; i++ {
		lines = append(lines, "Body text on line.")
	}
	lines = append(lines, "14 Oni su otišli kući.", "Ostali su čekali do jutra.")
	got := p.processPageFootnotes(strings.Join(lines, "\n"))
	if !strings.Contains(got, "Ostali su čekali") {
		t.Errorf("text without a footnote reference was deleted:\n%s", got)
	}
}

func TestProcessPageFootnotesIgnoresMidPageNumbers(t *testing.T) {
	p := newProcessor()

	// A page number "5" appearing after only 3 lines should NOT trigger footnote mode.
	text := "Line one.\nLine two.\nLine three.\n5\nLine four.\nLine five."
	got := p.processPageFootnotes(text)
	if !strings.Contains(got, "Line four.") {
		t.Errorf("mid-page number should not cut off content; got:\n%s", got)
	}
}

// --- splitOnHeadings ---

func TestSplitOnHeadingsRecognisesKeywords(t *testing.T) {
	g := newGenerator()

	text := "Glava 1\nFirst chapter content here.\nGlava 2\nSecond chapter content here."
	chapters := g.splitOnHeadings(text)
	if len(chapters) != 2 {
		t.Fatalf("expected 2 chapters, got %d", len(chapters))
	}
	if chapters[0].Title != "Glava 1" {
		t.Errorf("unexpected title %q", chapters[0].Title)
	}
	if !strings.Contains(chapters[0].Content, "First chapter") {
		t.Errorf("unexpected content %q", chapters[0].Content)
	}
}

func TestSplitOnHeadingsRomanNumerals(t *testing.T) {
	g := newGenerator()

	text := "I.\nOpening content.\nII.\nClosing content."
	chapters := g.splitOnHeadings(text)
	if len(chapters) != 2 {
		t.Fatalf("expected 2 chapters, got %d: %v", len(chapters), chapters)
	}
}

func TestSplitOnHeadingsArabicNumeralsWithDot(t *testing.T) {
	g := newGenerator()

	text := "1.\nFirst content.\n42\nStill first.\n2.\nSecond content.\n3.\nThird content.\n" +
		"Sadržaj\n1.\n2.\n3."
	chapters := g.splitOnHeadings(text)
	if len(chapters) != 3 {
		t.Fatalf("expected 3 chapters, got %d: %v", len(chapters), chapters)
	}
	if chapters[1].Title != "2." || !strings.HasPrefix(chapters[1].Content, "Second") {
		t.Errorf("unexpected second chapter %+v", chapters[1])
	}
	if !strings.Contains(chapters[0].Content, "Still first.") {
		t.Errorf("bare page number should not split: %q", chapters[0].Content)
	}
}

func TestDetectNumberedHeadingsIgnoresPageNumbers(t *testing.T) {
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, "Some body text on this page.", strconv.Itoa(i))
	}
	if got, _ := detectNumberedHeadings(lines, 10); len(got) != 0 {
		t.Errorf("page numbers detected as headings: %v", got)
	}
}

func TestDetectNumberedHeadingsInterleavedWithPageNumbers(t *testing.T) {
	var lines []string
	chapter := 0
	for page := 1; page <= 12; page++ {
		lines = append(lines, strconv.Itoa(page))
		if page%3 == 1 {
			chapter++
			lines = append(lines, strconv.Itoa(chapter))
		}
		lines = append(lines, "Body text.")
	}
	got, pages := detectNumberedHeadings(lines, 12)
	if len(got) != 4 {
		t.Fatalf("expected 4 chapter headings, got %d: %v", len(got), got)
	}
	for l := range got {
		if l == 0 || lines[l-1] == "Body text." {
			t.Errorf("line %d (%q) is a page number, not a chapter", l, lines[l])
		}
	}
	if len(pages) != 12 {
		t.Errorf("expected 12 page-number lines, got %d", len(pages))
	}
}

func TestSplitOnHeadingsRejoinsSentenceAcrossPageBreak(t *testing.T) {
	g := newGenerator()
	cases := []struct {
		name, text, want string
	}{
		{"no punctuation before break", "Ona je rekla da\n\n\fnema nikoga.", "Ona je rekla da\nnema nikoga."},
		{"comma, uppercase next", "Tu je bio,\n\n\fIvan i ona.", "Tu je bio,\nIvan i ona."},
		{"sentence end, lowercase next", "Rekao je dr.\n\fjoš nešto.", "Rekao je dr.\njoš nešto."},
		{"sentence end, uppercase next stays a paragraph", "Kraj priče.\n\fNova priča.", "Kraj priče.\n\nNova priča."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chapters := g.splitOnHeadings(tc.text)
			if len(chapters) != 1 || chapters[0].Content != tc.want {
				t.Errorf("got %+v, want %q", chapters, tc.want)
			}
		})
	}
}

func TestSplitOnHeadingsDropsPageNumberAtPageBreak(t *testing.T) {
	g := newGenerator()
	var b strings.Builder
	for i := 1; i <= 8; i++ {
		b.WriteString("Tekst koji se nastavlja i\n\n" + strconv.Itoa(i) + "\n\f")
	}
	chapters := g.splitIntoChapters(b.String())
	content := chapters[0].Content
	if strings.Contains(content, "\n\n") || strings.ContainsAny(content, "12345678\f") {
		t.Errorf("page numbers or breaks left in text: %q", content)
	}
}

func TestSplitOnHeadingsDropsTableOfContents(t *testing.T) {
	g := newGenerator()
	for name, text := range map[string]string{
		"at the end":   "1.\nPrvi tekst.\n2.\nDrugi tekst.\n3.\nTreći tekst.\n\nSadržaj\n1.\n2.\n3.\n",
		"at the start": "Sadržaj\n1.\n2.\n3.\n\n1.\nPrvi tekst.\n2.\nDrugi tekst.\n3.\nTreći tekst.\n",
	} {
		t.Run(name, func(t *testing.T) {
			chapters := g.splitOnHeadings(text)
			if len(chapters) != 3 {
				t.Fatalf("expected 3 chapters, got %d: %+v", len(chapters), chapters)
			}
			for _, ch := range chapters {
				if strings.Contains(ch.Content, "Sadržaj") {
					t.Errorf("table of contents left in %q", ch.Content)
				}
			}
			if chapters[2].Content != "Treći tekst." {
				t.Errorf("last chapter = %q", chapters[2].Content)
			}
		})
	}
}

func TestDetectNumberedHeadingsKeywordShape(t *testing.T) {
	lines := []string{"Glava I", "a", "Glava II", "b", "Glava III", "c", "Glava 7 je bila", "d"}
	got, _ := detectNumberedHeadings(lines, 50)
	if len(got) != 3 || !got[0] || !got[2] || !got[4] {
		t.Errorf("unexpected headings %v", got)
	}
}

func TestSplitOnHeadingsKnownSections(t *testing.T) {
	g := newGenerator()

	text := "UVOD\nIntroductory text.\nPOGOVOR\nAfterword text."
	chapters := g.splitOnHeadings(text)
	if len(chapters) != 2 {
		t.Fatalf("expected 2 chapters, got %d", len(chapters))
	}
}

func TestSplitOnHeadingsNoHeadingsReturnsEmpty(t *testing.T) {
	g := newGenerator()

	text := "Just some plain text with no headings at all."
	chapters := g.splitOnHeadings(text)
	// Single chunk with default title — still 1 chapter
	if len(chapters) != 1 {
		t.Fatalf("expected 1 chapter, got %d", len(chapters))
	}
}

// --- splitByWordCount ---

func TestSplitByWordCountChunksLongText(t *testing.T) {
	g := newGenerator()

	// Build text with ~3000 words → should produce at least 2 chapters
	para := strings.Repeat("word ", 200) // 200 words per paragraph
	var paras []string
	for i := 0; i < 16; i++ {
		paras = append(paras, para)
	}
	text := strings.Join(paras, "\n\n")

	chapters := g.splitByWordCount(text)
	if len(chapters) < 2 {
		t.Errorf("expected multiple chapters for long text, got %d", len(chapters))
	}
}

func TestSplitByWordCountShortTextSingleChapter(t *testing.T) {
	g := newGenerator()

	text := "Short text.\n\nNot many words here."
	chapters := g.splitByWordCount(text)
	if len(chapters) != 1 {
		t.Errorf("expected 1 chapter for short text, got %d", len(chapters))
	}
}

// --- splitIntoChapters prefers headings ---

func TestSplitIntoChaptersUsesHeadingsWhenPresent(t *testing.T) {
	g := newGenerator()

	text := "Chapter I\nContent of first.\nChapter II\nContent of second."
	chapters := g.splitIntoChapters(text)
	if len(chapters) < 2 {
		t.Errorf("expected heading-based split, got %d chapters", len(chapters))
	}
}

// --- detectRepeatingHeadersFooters ---

func TestDetectRepeatingHeaders(t *testing.T) {
	// Simulate 10 pages where "Strange Beginnings" repeats at top
	pages := make([]string, 10)
	for i := range pages {
		pages[i] = fmt.Sprintf("Strange Beginnings\n\n%d\n\nFirst paragraph of page %d.\n\nSecond paragraph %d.\n\nThird paragraph %d.\n\nFourth paragraph %d.\n\nFifth paragraph %d.\n\nSixth ending %d.", i+20, i+1, i+1, i+1, i+1, i+1, i+1)
	}
	headers, footers := detectRepeatingHeadersFooters(pages)
	if !headers["Strange Beginnings"] {
		t.Errorf("expected 'Strange Beginnings' detected as header, got headers: %v", headers)
	}
	if len(footers) != 0 {
		t.Errorf("expected no footers, got: %v", footers)
	}
}

func TestDetectRepeatingHeadersUppercase(t *testing.T) {
	pages := make([]string, 10)
	for i := range pages {
		pages[i] = fmt.Sprintf("MYTH AND REALITY\n\n%d\n\nBody text page %d.", i+1, i+1)
	}
	headers, _ := detectRepeatingHeadersFooters(pages)
	if !headers["MYTH AND REALITY"] {
		t.Errorf("expected 'MYTH AND REALITY' detected as header, got: %v", headers)
	}
}

func TestDetectRepeatingHeadersNoRepetition(t *testing.T) {
	pages := []string{
		"Unique title one\n\n1\n\nFirst paragraph of body text.\n\nSecond paragraph.\n\nThird.",
		"Different title\n\n2\n\nAnother body paragraph here.\n\nMore content.\n\nEnding.",
		"Another heading\n\n3\n\nYet more content in this page.\n\nExtra text.\n\nDone.",
		"Yet another\n\n4\n\nFinal page body content here.\n\nSome more.\n\nFinished.",
	}
	headers, footers := detectRepeatingHeadersFooters(pages)
	if len(headers) != 0 {
		t.Errorf("expected no headers detected, got: %v", headers)
	}
	if len(footers) != 0 {
		t.Errorf("expected no footers, got: %v", footers)
	}
}

func TestStripDetectedHeaders(t *testing.T) {
	headers := map[string]bool{"Strange Beginnings": true}
	footers := map[string]bool{}
	page := "Strange Beginnings\n\n42\n\nBody content follows here.\n\nMore content."
	got := stripDetectedHeaders(page, headers, footers)
	if strings.Contains(got, "Strange Beginnings") {
		t.Errorf("expected header stripped, got:\n%s", got)
	}
	if strings.Contains(got, "42") {
		t.Errorf("expected page number stripped, got:\n%s", got)
	}
	if !strings.Contains(got, "Body content") {
		t.Errorf("expected body preserved, got:\n%s", got)
	}
}

func TestStripDetectedHeadersNoMatch(t *testing.T) {
	headers := map[string]bool{"Some Other Header": true}
	footers := map[string]bool{}
	page := "Normal body text.\n\nSecond paragraph.\n\nThird paragraph."
	got := stripDetectedHeaders(page, headers, footers)
	if got != page {
		t.Errorf("expected unchanged text, got:\n%s", got)
	}
}

// --- processFootnotes ---

func TestProcessFootnotesNoFormFeed(t *testing.T) {
	p := newProcessor()
	text := "Body text.\nMore body.\nFootnote marker."
	opts := ProcessOptions{
		SmartOCR: false, ForceOCR: false,
		StripHeaders: true, StripFootnotes: true, TextOnly: false,
	}
	got := p.processFootnotes(text, opts)
	if got != text {
		t.Errorf("expected unchanged text without form feeds, got:\n%s", got)
	}
}

func TestProcessFootnotesStripsFootnotesAcrossPages(t *testing.T) {
	p := newProcessor()
	opts := ProcessOptions{
		SmartOCR: false, ForceOCR: false,
		StripHeaders: false, StripFootnotes: true, TextOnly: false,
	}

	// Build two pages separated by \f; second page has footnote at bottom.
	var p2lines []string
	for i := 0; i < 18; i++ {
		p2lines = append(p2lines, "Body text.")
	}
	p2lines = append(p2lines, "More body1.")
	p2lines = append(p2lines, "Another line.")
	p2lines = append(p2lines, "1")
	p2lines = append(p2lines, "Footnote content here.")
	page2 := strings.Join(p2lines, "\n")

	text := "First page body.\n\f" + page2
	got := p.processFootnotes(text, opts)
	if strings.Contains(got, "Footnote content here.") {
		t.Errorf("expected footnote stripped from page, got:\n%s", got)
	}
	if !strings.Contains(got, "Body text.") {
		t.Errorf("expected body text preserved, got:\n%s", got)
	}
}

func TestProcessFootnotesStripHeadersSkipsFirstPage(t *testing.T) {
	p := newProcessor()
	opts := ProcessOptions{
		SmartOCR: false, ForceOCR: false,
		StripHeaders: true, StripFootnotes: false, TextOnly: false,
		StripCaptions: false,
	}

	// Build enough pages with repeated header for detection to trigger.
	// First page content should NOT be stripped (i==0).
	var pages []string
	pages = append(pages, "First page body text without header.")
	for i := 0; i < 5; i++ {
		pages = append(pages, fmt.Sprintf("Running Title\n\n%d\n\nBody text page %d.", i+2, i+2))
	}
	text := strings.Join(pages, "\f")

	got := p.processFootnotes(text, opts)
	if !strings.Contains(got, "First page body text") {
		t.Errorf("expected first-page content preserved, got:\n%s", got)
	}
	if strings.Contains(got, "Running Title") {
		t.Errorf("expected repeated header stripped from subsequent pages, got:\n%s", got)
	}
}

// --- assignImagesToChapters ---

func TestAssignImagesToChapters(t *testing.T) {
	chapters := []EPUBChapter{
		{Title: "Ch1", Content: "content1", Images: nil},
		{Title: "Ch2", Content: "content2", Images: nil},
		{Title: "Ch3", Content: "content3", Images: nil},
	}
	images := []PDFImage{
		{Name: "img1.png", Data: nil, MimeType: "image/png", PageNum: 1, FigNum: 0, Caption: "", WidthFraction: 0},
		{Name: "img2.png", Data: nil, MimeType: "image/png", PageNum: 5, FigNum: 0, Caption: "", WidthFraction: 0},
		{Name: "img3.png", Data: nil, MimeType: "image/png", PageNum: 9, FigNum: 0, Caption: "", WidthFraction: 0},
	}
	assignImagesToChapters(chapters, images, 10)

	total := 0
	for _, ch := range chapters {
		total += len(ch.Images)
	}
	if total != 3 {
		t.Errorf("expected all 3 images assigned, got %d", total)
	}
}

func TestAssignImagesToChaptersZeroTotalPages(t *testing.T) {
	chapters := []EPUBChapter{
		{Title: "Ch1", Content: "c", Images: nil},
	}
	images := []PDFImage{
		{Name: "img.png", Data: nil, MimeType: "image/png", PageNum: 1, FigNum: 0, Caption: "", WidthFraction: 0},
	}
	// totalPages=0 should not panic (guarded to 1 internally)
	assignImagesToChapters(chapters, images, 0)
	if len(chapters[0].Images) != 1 {
		t.Errorf("expected image assigned to only chapter, got %d", len(chapters[0].Images))
	}
}

// --- GenerateFromText ---

func TestGenerateFromTextBasic(t *testing.T) {
	g := newGenerator()
	result, err := g.GenerateFromText("Glava 1\nFirst chapter.\nGlava 2\nSecond chapter.", nil, 0, "Test", "Author", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Title != "Test" {
		t.Errorf("expected title 'Test', got %q", result.Title)
	}
	if result.Author != "Author" {
		t.Errorf("expected author 'Author', got %q", result.Author)
	}
	if len(result.Chapters) < 2 {
		t.Errorf("expected at least 2 chapters, got %d", len(result.Chapters))
	}
}

func TestGenerateFromTextEmpty(t *testing.T) {
	g := newGenerator()
	result, err := g.GenerateFromText("", nil, 0, "Empty", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
}

func TestGenerateFromTextLanguage(t *testing.T) {
	g := newGenerator()

	t.Run("passes language through", func(t *testing.T) {
		result, err := g.GenerateFromText("Some text.", nil, 0, "Book", "Author", "hr")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Language != "hr" {
			t.Errorf("expected language 'hr', got %q", result.Language)
		}
	})

	t.Run("defaults to en when empty", func(t *testing.T) {
		result, err := g.GenerateFromText("Some text.", nil, 0, "Book", "Author", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Language != "en" {
			t.Errorf("expected language 'en' for empty string, got %q", result.Language)
		}
	})
}

// --- splitIntoChapters falls back to word-count split ---

func TestSplitIntoChaptersFallsBackToWordCount(t *testing.T) {
	g := newGenerator()
	// Build a long text with no headings — should trigger word-count split.
	para := strings.Repeat("word ", 200)
	var paras []string
	for i := 0; i < 16; i++ {
		paras = append(paras, fmt.Sprintf("Paragraph %d: %s", i, para))
	}
	text := strings.Join(paras, "\n\n")
	chapters := g.splitIntoChapters(text)
	if len(chapters) < 2 {
		t.Errorf("expected word-count fallback to produce multiple chapters, got %d", len(chapters))
	}
}

// --- Additional edge case tests ---

func TestSplitOnHeadingsWithMixedContent(t *testing.T) {
	g := newGenerator()

	// Mix of headings and regular text
	text := "Some intro text.\nGlava 1\nChapter one content.\nSome text between.\nGlava 2\nChapter two content."
	chapters := g.splitOnHeadings(text)

	// Should find at least 2 chapters
	if len(chapters) < 2 {
		t.Errorf("expected at least 2 chapters, got %d", len(chapters))
	}
}

func TestSplitOnHeadingsWithWhitespace(t *testing.T) {
	g := newGenerator()

	// Headings with whitespace
	text := "   Glava 1   \nContent here.\n   Glava 2   \nMore content."
	chapters := g.splitOnHeadings(text)

	if len(chapters) < 2 {
		t.Errorf("expected at least 2 chapters, got %d", len(chapters))
	}
}

func TestSplitOnHeadingsRomanNumeralsMultiple(t *testing.T) {
	g := newGenerator()

	// Multiple roman numerals
	text := "I.\nFirst.\nII.\nSecond.\nIII.\nThird.\nIV.\nFourth."
	chapters := g.splitOnHeadings(text)

	if len(chapters) < 4 {
		t.Errorf("expected at least 4 chapters, got %d", len(chapters))
	}
}

func TestSplitByWordCountExactlyAtBoundary(t *testing.T) {
	g := newGenerator()

	// Build text that's exactly around the chapter word boundary
	words := make([]string, 1500) // Exactly at default boundary
	for i := range words {
		words[i] = "word"
	}
	text := strings.Join(words, " ")

	chapters := g.splitByWordCount(text)

	// With exactly 1500 words, should be 1 chapter
	if len(chapters) != 1 {
		t.Errorf("expected 1 chapter with exactly boundary words, got %d", len(chapters))
	}
}

func TestSplitByWordCountOverBoundary(t *testing.T) {
	g := newGenerator()

	// Build text just over the chapter word boundary with paragraph separators.
	// splitByWordCount splits on "\n\n" boundaries, so each paragraph must be
	// separated by a double newline.
	var paras []string
	for i := 0; i < 16; i++ {
		paras = append(paras, strings.Repeat("word ", 100))
	}
	text := strings.Join(paras, "\n\n") // 1600 words across 16 paragraphs

	chapters := g.splitByWordCount(text)

	// Should split into 2 chapters (1500 word boundary)
	if len(chapters) < 2 {
		t.Errorf("expected at least 2 chapters, got %d", len(chapters))
	}
}

func TestAssignImagesToChaptersWithImagesOnChapterBoundaries(t *testing.T) {
	// Images exactly on chapter boundaries
	chapters := []EPUBChapter{
		{Title: "Ch1", Content: "content1", Images: nil},
		{Title: "Ch2", Content: "content2", Images: nil},
	}
	// Image on page 1 (Ch1), page 2 (between chapters), page 3 (Ch2)
	images := []PDFImage{
		{Name: "img1.png", Data: nil, MimeType: "image/png", PageNum: 1, FigNum: 0, Caption: "", WidthFraction: 0},
		{Name: "img2.png", Data: nil, MimeType: "image/png", PageNum: 2, FigNum: 0, Caption: "", WidthFraction: 0},
		{Name: "img3.png", Data: nil, MimeType: "image/png", PageNum: 3, FigNum: 0, Caption: "", WidthFraction: 0},
	}
	assignImagesToChapters(chapters, images, 4)

	// Check distribution
	total := 0
	for _, ch := range chapters {
		total += len(ch.Images)
	}
	if total != 3 {
		t.Errorf("expected all 3 images assigned, got %d", total)
	}
}

func TestAssignImagesToChaptersWithManyImages(t *testing.T) {
	// Many images
	chapters := []EPUBChapter{
		{Title: "Ch1", Content: "content1", Images: nil},
		{Title: "Ch2", Content: "content2", Images: nil},
	}
	images := make([]PDFImage, 100)
	for i := range images {
		images[i] = PDFImage{
			Name:          "img.png",
			Data:          nil,
			MimeType:      "image/png",
			PageNum:       i + 1,
			FigNum:        0,
			Caption:       "",
			WidthFraction: 0,
		}
	}
	assignImagesToChapters(chapters, images, 100)

	// Should distribute roughly equally
	total := 0
	for _, ch := range chapters {
		total += len(ch.Images)
	}
	if total != 100 {
		t.Errorf("expected 100 images assigned, got %d", total)
	}
}
