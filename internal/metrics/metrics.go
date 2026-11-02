package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	HTTPRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "http_requests_total",
			Help:        "Total number of HTTP requests",
			Namespace:   "",
			Subsystem:   "",
			ConstLabels: nil,
		},
		[]string{"method", "path", "status"},
	)

	HTTPRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:                            "http_request_duration_seconds",
			Help:                            "HTTP request duration in seconds",
			Buckets:                         []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
			Namespace:                       "",
			Subsystem:                       "",
			ConstLabels:                     nil,
			NativeHistogramBucketFactor:     0,
			NativeHistogramZeroThreshold:    0,
			NativeHistogramMaxBucketNumber:  0,
			NativeHistogramMinResetDuration: 0,
			NativeHistogramMaxZeroThreshold: 0,
			NativeHistogramMaxExemplars:     0,
			NativeHistogramExemplarTTL:      0,
		},
		[]string{"method", "path"},
	)

	DocumentsProcessedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "documents_processed_total",
			Help:        "Total number of documents processed",
			Namespace:   "",
			Subsystem:   "",
			ConstLabels: nil,
		},
		[]string{"status"},
	)

	OCRCallsTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name:        "ocr_calls_total",
			Help:        "Total number of OCR API calls",
			Namespace:   "",
			Subsystem:   "",
			ConstLabels: nil,
		},
	)

	ActiveRequests = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name:        "http_active_requests",
			Help:        "Number of currently active HTTP requests",
			Namespace:   "",
			Subsystem:   "",
			ConstLabels: nil,
		},
	)

	DocumentsInProgress = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name:        "documents_in_progress",
			Help:        "Number of documents currently being processed",
			Namespace:   "",
			Subsystem:   "",
			ConstLabels: nil,
		},
	)

	OCRProcessingDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:                            "ocr_processing_duration_seconds",
			Help:                            "OCR processing duration in seconds",
			Buckets:                         []float64{0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
			Namespace:                       "",
			Subsystem:                       "",
			ConstLabels:                     nil,
			NativeHistogramBucketFactor:     0,
			NativeHistogramZeroThreshold:    0,
			NativeHistogramMaxBucketNumber:  0,
			NativeHistogramMinResetDuration: 0,
			NativeHistogramMaxZeroThreshold: 0,
			NativeHistogramMaxExemplars:     0,
			NativeHistogramExemplarTTL:      0,
		},
	)
)

func RecordRequest(method, path string, status int, duration float64) {
	HTTPRequestsTotal.WithLabelValues(method, path, statusToString(status)).Inc()
	HTTPRequestDuration.WithLabelValues(method, path).Observe(duration)
}

func RecordDocumentProcessed(success bool) {
	status := "success"
	if !success {
		status = "error"
	}
	DocumentsProcessedTotal.WithLabelValues(status).Inc()
}

func RecordOCRCall() {
	OCRCallsTotal.Inc()
}

func RecordOCRProcessing(duration float64) {
	OCRProcessingDuration.Observe(duration)
}

func IncActiveRequests() {
	ActiveRequests.Inc()
}

func DecActiveRequests() {
	ActiveRequests.Dec()
}

func IncDocumentsInProgress() {
	DocumentsInProgress.Inc()
}

func DecDocumentsInProgress() {
	DocumentsInProgress.Dec()
}

func statusToString(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	default:
		return "other"
	}
}

func Middleware(metricsPath string, next http.Handler) http.Handler {
	if metricsPath == "" {
		metricsPath = "/metrics"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == metricsPath {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now()

		IncActiveRequests()
		defer DecActiveRequests()

		wrapped := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(wrapped, r)

		duration := time.Since(start).Seconds()

		RecordRequest(r.Method, r.URL.Path, wrapped.statusCode, duration)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.statusCode = code
	r.ResponseWriter.WriteHeader(code)
}

// Required for SSE streaming to pass through this middleware.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
