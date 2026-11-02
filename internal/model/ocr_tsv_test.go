package model

import (
	"math"
	"testing"
)

func TestParseTesseractTSV(t *testing.T) {
	tsv := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"1\t1\t0\t0\t0\t0\t0\t0\t1000\t2000\t-1\t\n" +
		"4\t1\t1\t1\t1\t0\t100\t200\t500\t40\t-1\t\n" +
		"5\t1\t1\t1\t1\t1\t100\t200\t200\t40\t95\tZdravo\n" +
		"5\t1\t1\t1\t1\t2\t320\t200\t280\t40\t95\tsvijete\n" +
		"4\t1\t1\t1\t2\t0\t100\t260\t300\t40\t-1\t\n" +
		"5\t1\t1\t1\t2\t1\t100\t260\t300\t40\t95\tčšž\n" +
		"4\t1\t2\t1\t1\t0\t0\t0\t10\t10\t-1\t\n"

	r := parseTesseractTSV([]byte(tsv))
	if r.Text != "Zdravo svijete\nčšž" {
		t.Fatalf("text = %q", r.Text)
	}
	if len(r.Obs) != 2 {
		t.Fatalf("obs = %d, want 2", len(r.Obs))
	}
	o := r.Obs[0]
	want := ocrObs{T: "Zdravo svijete", X: 0.1, Y: 1 - 240.0/2000, W: 0.5, H: 0.02}
	if o.T != want.T || math.Abs(o.X-want.X) > 1e-9 || math.Abs(o.Y-want.Y) > 1e-9 ||
		math.Abs(o.W-want.W) > 1e-9 || math.Abs(o.H-want.H) > 1e-9 {
		t.Fatalf("obs[0] = %+v, want %+v", o, want)
	}
	if r.Obs[1].top() >= o.top() {
		t.Fatalf("second line should be lower on the page")
	}
}

func TestParseTesseractTSVEmpty(t *testing.T) {
	if r := parseTesseractTSV(nil); r.Text != "" || r.Obs != nil {
		t.Fatalf("got %+v", r)
	}
}

func TestScanFontRe(t *testing.T) {
	for name, want := range map[string]bool{
		"AAAAAB+Fd431742":               true,
		"GlyphLessFont":                 true,
		"AAAAAA+GlyphLessFont":          true,
		"AAAAAA+TimesNewRomanPS-BoldMT": false,
		"BCDEEE+Calibri":                false,
		"TimesNewRomanPSMT":             false,
	} {
		if got := scanFontRe.MatchString(name); got != want {
			t.Errorf("scanFontRe(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestCountFullPageImages(t *testing.T) {
	list := "page   num  type   width height color comp bpc  enc interp  object ID x-ppi y-ppi size ratio\n" +
		"----------------------------------------------------------------------\n" +
		"   1     0 image    1241  1754  rgb     3   8  image  no        11  0   150   150  468K 7.3%\n" +
		"   1     1 smask    1241  1754  gray    1   8  image  no        11  0   150   150  468K 7.3%\n" +
		"   2     2 image     280   485  rgb     3   8  jpeg   no         4  0    34    41 54.1K  14%\n" +
		"   3     3 image      66    90  rgb     3   8  jpeg   no        16  0    96    96 3700B  21%\n"
	if got := countFullPageImages(list, 595.276); got != 2 {
		t.Errorf("countFullPageImages = %d, want 2", got)
	}
}
