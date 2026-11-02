package model

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg" // register JPEG decoder
	"image/png"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ocrObs coordinates are normalised with the origin at the bottom-left.
type ocrObs struct {
	T string
	X float64
	Y float64
	W float64
	H float64
}

func (o ocrObs) top() float64 { return o.Y + o.H }

type ocrPageResult struct {
	Text string
	Obs  []ocrObs
}

type tsvLineKey struct{ block, par, line int }

func runOCR(ctx context.Context, imgPath, lang string) ocrPageResult {
	cmd := exec.CommandContext(ctx, "tesseract", imgPath, "stdout", "-l", lang, "tsv")
	cmd.Env = append(os.Environ(), "OMP_NUM_THREADS=1")
	out, err := cmd.Output()
	if err != nil {
		return ocrPageResult{Text: "", Obs: nil}
	}
	return parseTesseractTSV(out)
}

func parseTesseractTSV(out []byte) ocrPageResult {
	var pageW, pageH float64
	var order []tsvLineKey
	boxes := map[tsvLineKey][4]float64{}
	words := map[tsvLineKey][]string{}
	for i, row := range strings.Split(string(out), "\n") {
		if i == 0 {
			continue
		}
		cols := strings.Split(strings.TrimRight(row, "\r"), "\t")
		if len(cols) < 12 {
			continue
		}
		n := make([]int, 10)
		for j := range n {
			n[j], _ = strconv.Atoi(cols[j])
		}
		level := n[0]
		key := tsvLineKey{block: n[2], par: n[3], line: n[4]}
		left, top, w, h := float64(n[6]), float64(n[7]), float64(n[8]), float64(n[9])
		switch level {
		case 1:
			pageW, pageH = w, h
		case 4:
			if _, seen := boxes[key]; !seen {
				order = append(order, key)
			}
			boxes[key] = [4]float64{left, top, w, h}
		case 5:
			if t := strings.TrimSpace(cols[11]); t != "" {
				words[key] = append(words[key], t)
			}
		}
	}
	if pageW <= 0 || pageH <= 0 {
		return ocrPageResult{Text: "", Obs: nil}
	}
	var obs []ocrObs
	var lines []string
	for _, key := range order {
		ws := words[key]
		if len(ws) == 0 {
			continue
		}
		b := boxes[key]
		text := strings.Join(ws, " ")
		lines = append(lines, text)
		obs = append(obs, ocrObs{
			T: text,
			X: b[0] / pageW,
			Y: 1 - (b[1]+b[3])/pageH,
			W: b[2] / pageW,
			H: b[3] / pageH,
		})
	}
	return ocrPageResult{Text: strings.Join(lines, "\n"), Obs: obs}
}

var figureCapRe = regexp.MustCompile(`(?i)^fig\.?\s*(\d+)`)

func cropFigures(imgPath string, obs []ocrObs, pageNum int) []PDFImage {
	if len(obs) < 2 || imgPath == "" {
		return nil
	}

	sorted := make([]ocrObs, len(obs))
	copy(sorted, obs)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].top() > sorted[j].top()
	})

	f, err := os.Open(imgPath)
	if err != nil {
		return nil
	}
	img, _, err := image.Decode(f)
	f.Close()
	if err != nil {
		return nil
	}
	imgW := img.Bounds().Dx()
	imgH := img.Bounds().Dy()

	const (
		minGap         = 0.04
		minHeight      = 0.05
		capLineSep     = 0.020
		rightColThresh = 0.40
	)

	figSeen := map[int]bool{}
	var figures []PDFImage

	appendFig := func(figNum, topPx, bottomPx, leftPx, rightPx int, caption string) {
		if topPx < 0 {
			topPx = 0
		}
		if bottomPx > imgH {
			bottomPx = imgH
		}
		if rightPx > imgW {
			rightPx = imgW
		}
		if bottomPx <= topPx || rightPx <= leftPx {
			return
		}
		rect := image.Rect(leftPx, topPx, rightPx, bottomPx)
		cropped := cropImage(img, rect)
		var buf bytes.Buffer
		if err := png.Encode(&buf, cropped); err != nil {
			return
		}
		wf := float64(rightPx-leftPx) / float64(imgW)
		if wf <= 0 || wf > 1 {
			wf = 1
		}
		figures = append(figures, PDFImage{
			Name:          fmt.Sprintf("fig%03d_p%d.png", figNum, pageNum),
			Data:          buf.Bytes(),
			MimeType:      "image/png",
			PageNum:       pageNum,
			FigNum:        figNum,
			Caption:       caption,
			WidthFraction: wf,
		})
		figSeen[figNum] = true
	}

	collectCaption := func(start int) (float64, int, string) {
		capMinY := sorted[start].Y
		j := start
		for j+1 < len(sorted) {
			separation := sorted[j].Y - sorted[j+1].top()
			if separation > capLineSep {
				break
			}
			capMinY = sorted[j+1].Y
			j++
		}
		var lines []string
		for k := start; k <= j; k++ {
			lines = append(lines, strings.TrimSpace(sorted[k].T))
		}
		caption := strings.Join(lines, " ")
		const maxCaptionRunes = 500
		if runes := []rune(caption); len(runes) > maxCaptionRunes {
			caption = string(runes[:maxCaptionRunes])
		}
		return capMinY, j, caption
	}

	for i := 0; i < len(sorted)-1; i++ {
		above := sorted[i]
		below := sorted[i+1]

		gap := above.Y - below.top()
		if gap < minGap {
			continue
		}

		m := figureCapRe.FindStringSubmatch(strings.TrimSpace(below.T))
		if m == nil {
			continue
		}
		figNum, _ := strconv.Atoi(m[1])

		capMinY, j, caption := collectCaption(i + 1)

		figTop := above.Y
		figBottom := capMinY
		if figTop-figBottom < minHeight {
			i = j
			continue
		}

		topPx := int((1.0 - figTop) * float64(imgH))
		bottomPx := int((1.0 - figBottom) * float64(imgH))
		appendFig(figNum, topPx, bottomPx, 0, imgW, caption)
		i = j
	}

	for ci, capObs := range sorted {
		m := figureCapRe.FindStringSubmatch(strings.TrimSpace(capObs.T))
		if m == nil {
			continue
		}
		figNum, _ := strconv.Atoi(m[1])
		if figSeen[figNum] {
			continue
		}

		aboveSlice := sorted[:ci]
		if len(aboveSlice) == 0 {
			continue
		}

		allRight := true
		minX := 1.0
		maxTop := 0.0
		for _, o := range aboveSlice {
			if o.X < rightColThresh {
				allRight = false
				break
			}
			if o.X < minX {
				minX = o.X
			}
			if o.top() > maxTop {
				maxTop = o.top()
			}
		}
		if !allRight {
			continue
		}

		figTop := maxTop
		figBottom := capObs.Y
		if figTop-figBottom < minHeight {
			continue
		}

		rightPx := int(minX * float64(imgW))
		topPx := int((1.0 - figTop) * float64(imgH))
		bottomPx := int((1.0 - figBottom) * float64(imgH))

		caption := strings.TrimSpace(capObs.T)
		appendFig(figNum, topPx, bottomPx, 0, rightPx, caption)
	}

	return figures
}

func cropImage(src image.Image, rect image.Rectangle) image.Image {
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	if si, ok := src.(subImager); ok {
		return si.SubImage(rect)
	}
	dst := image.NewNRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	draw.Draw(dst, dst.Bounds(), src, rect.Min, draw.Src)
	return dst
}
