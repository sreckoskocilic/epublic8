# epublic8

A web-based PDF to EPUB converter with OCR support.

## Requirements

- Go 1.26+
- `poppler-utils` (pdftotext, pdftoppm, pdfimages)
- `tesseract` with `srp_latn` and `hrv` language data (Debian: `tesseract-ocr-srp-latn tesseract-ocr-hrv`; macOS: `brew install tesseract tesseract-lang`)

## Run

```bash
go build -o bin/epublic8 ./cmd/server
./bin/epublic8
```

Open http://localhost:8080, drag and drop a PDF, download the EPUB.

### Docker

```bash
docker build -t epublic8 .
docker run -p 8080:8080 --cpus 2 --memory 2g \
  -e GOMAXPROCS=2 epublic8
```

## Configuration

Environment variables, or a YAML file passed with `-config config.yaml` (or `CONFIG_PATH`). Env vars win over the file.

| Variable | YAML key | Default | Description |
|----------|----------|---------|-------------|
| `HTTP_HOST` | `server.httpHost` | `127.0.0.1` | Listen address; `0.0.0.0` accepts connections from other machines |
| `HTTP_PORT` | `server.httpPort` | `8080` | Server port |
| `OCR_CONCURRENCY` | `ocr.concurrency` | `GOMAXPROCS` | Max Tesseract processes at once, across all conversions |
| `OCR_LANGUAGES` | `ocr.languages` | `srp_latn+hrv, srp_latn, eng` | Tesseract languages, tried in order (comma-separated) |
| `EPUB_CHAPTER_WORDS` | `epub.chapterWords` | `1500` | Words per chapter when the book has no recognisable headings |
| `OUTPUT_DIR` | `epub.outputDir` | *(temp dir)* | Keep EPUBs and saved cluster profiles here across restarts |
| `EPUB_CLEANUP_ENABLED` | `cleanup.enabled` | `false` | Auto-delete old EPUBs in `OUTPUT_DIR` (always on for the temp dir) |
| `EPUB_RETENTION_HOURS` | `cleanup.retentionHours` | `24` | Age after which EPUBs are deleted |
| `EPUB_CLEANUP_INTERVAL_HOURS` | `cleanup.intervalHours` | `1` | How often cleanup runs |
| `BASIC_AUTH` | `security.basicAuth` | - | `username:password` or bcrypt hash for upload/download |
| `ALLOWED_HOSTS` | `security.allowedHosts` | - | Reject requests whose Host header is not listed |
| `METRICS_ENABLED`, `METRICS_PATH` | `metrics.enabled`, `metrics.path` | `true`, `/metrics` | Prometheus metrics |
| `TRACING_ENABLED` | `tracing.enabled` | `false` | OpenTelemetry tracing (console exporter) |

Each Tesseract process is pinned to one thread (`OMP_NUM_THREADS=1`), so `OCR_CONCURRENCY` alone controls CPU use.

Example `config.yaml`:

```yaml
server:
  httpPort: "8080"
ocr:
  concurrency: 4
epub:
  outputDir: /Users/me/epubs
cleanup:
  enabled: true
  retentionHours: 72
```

## Supported Formats

**Input:** PDF, plain text, Markdown, HTML

**Output:** EPUB 2.0

### How it works

1. Upload via web UI (max 1 GB). Optional page range to process a subset of pages.
2. For PDFs the UI first runs **Analyze PDF**:
   - PDF already contains text (most e-books): analysis is skipped, conversion uses that text directly and takes about a second.
   - Scanned PDF: sample pages are OCR'd and the lines are grouped by font size (body, headings, captions, running headers). Untick the groups you don't want in the book. With `OUTPUT_DIR` set, the selection is remembered and offered again for similar books.
3. Text extraction via `pdftotext`. Falls back to Tesseract OCR (with figure detection) for scans, image-only pages or garbled CE-encoded fonts.
4. Chapter splitting on numbered headings learned from the book itself ("2.", "Glava 2", "Chapter II"…), known section words, or word count.
5. EPUB generated and served for download.

## Development

```bash
make test    # run tests
make lint    # golangci-lint
make all     # lint + test + build
```

## License

MIT
