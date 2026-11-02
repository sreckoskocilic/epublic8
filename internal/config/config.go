package config

import (
	"flag"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	OCR      OCRConfig      `yaml:"ocr"`
	EPUB     EPUBConfig     `yaml:"epub"`
	Cleanup  CleanupConfig  `yaml:"cleanup"`
	Security SecurityConfig `yaml:"security"`
	Tracing  TracingConfig  `yaml:"tracing"`
	Metrics  MetricsConfig  `yaml:"metrics"`
}

type ServerConfig struct {
	HTTPHost string `yaml:"httpHost" env:"HTTP_HOST"`
	HTTPPort string `yaml:"httpPort" env:"HTTP_PORT"`
}

type OCRConfig struct {
	Concurrency int `yaml:"concurrency" env:"OCR_CONCURRENCY"`

	Languages []string `yaml:"languages" env:"OCR_LANGUAGES"`
}

type EPUBConfig struct {
	ChapterWords int `yaml:"chapterWords" env:"EPUB_CHAPTER_WORDS"`

	OutputDir string `yaml:"outputDir" env:"OUTPUT_DIR"`
}

type CleanupConfig struct {
	Enabled bool `yaml:"enabled" env:"EPUB_CLEANUP_ENABLED"`

	RetentionHours int `yaml:"retentionHours" env:"EPUB_RETENTION_HOURS"`

	IntervalHours int `yaml:"intervalHours" env:"EPUB_CLEANUP_INTERVAL_HOURS"`
}

type SecurityConfig struct {
	BasicAuth string `yaml:"basicAuth" env:"BASIC_AUTH"`

	AllowedHosts []string `yaml:"allowedHosts" env:"ALLOWED_HOSTS"`
}

type TracingConfig struct {
	Enabled bool `yaml:"enabled" env:"TRACING_ENABLED"`

	ServiceName string `yaml:"serviceName" env:"TRACING_SERVICE_NAME"`

	ConsoleExporter bool `yaml:"consoleExporter" env:"TRACING_CONSOLE_EXPORTER"`
}

type MetricsConfig struct {
	Enabled bool `yaml:"enabled" env:"METRICS_ENABLED"`

	Path string `yaml:"path" env:"METRICS_PATH"`
}

func Default() *Config {
	return &Config{
		Server: ServerConfig{
			HTTPHost: "127.0.0.1",
			HTTPPort: "8080",
		},
		OCR: OCRConfig{
			Concurrency: max(1, runtime.GOMAXPROCS(0)),
			Languages:   []string{"srp_latn+hrv", "srp_latn", "eng"},
		},
		EPUB: EPUBConfig{
			ChapterWords: 1500,
			OutputDir:    "",
		},
		Cleanup: CleanupConfig{
			Enabled:        false,
			RetentionHours: 24,
			IntervalHours:  1,
		},
		Security: SecurityConfig{
			BasicAuth:    "",
			AllowedHosts: nil,
		},
		Tracing: TracingConfig{
			Enabled:         false,
			ServiceName:     "epublic8",
			ConsoleExporter: true,
		},
		Metrics: MetricsConfig{
			Enabled: true,
			Path:    "/metrics",
		},
	}
}

func Load(configPath string) (*Config, error) {
	cfg := Default()

	if configPath == "" {
		configPath = os.Getenv("CONFIG_PATH")
	}

	if configPath != "" {
		data, err := os.ReadFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read config file %s: %w", configPath, err)
		}

		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("failed to parse config file %s: %w", configPath, err)
		}
	}

	if err := applyEnvOverrides(cfg); err != nil {
		return nil, fmt.Errorf("failed to apply environment overrides: %w", err)
	}

	return cfg, nil
}

func LoadFromFlag() (*Config, error) {
	configPath := flag.String("config", "", "Path to YAML config file (or set CONFIG_PATH env var)")

	flag.Parse()

	flagConfigPath := ""
	if flag.Parsed() && *configPath != "" {
		flagConfigPath = *configPath
	}

	return Load(flagConfigPath)
}

func applyEnvOverrides(cfg *Config) error {
	if v, ok := os.LookupEnv("HTTP_HOST"); ok {
		cfg.Server.HTTPHost = v
	}
	if v := os.Getenv("HTTP_PORT"); v != "" {
		cfg.Server.HTTPPort = v
	}

	if v := os.Getenv("OCR_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			log.Printf("warning: invalid value for OCR_CONCURRENCY, using default %d", cfg.OCR.Concurrency)
		} else {
			cfg.OCR.Concurrency = n
		}
	}
	if v := os.Getenv("OCR_LANGUAGES"); v != "" {
		var langs []string
		for _, lang := range strings.Split(v, ",") {
			if lang = strings.TrimSpace(lang); lang != "" {
				langs = append(langs, lang)
			}
		}
		if len(langs) > 0 {
			cfg.OCR.Languages = langs
		}
	}

	if v := os.Getenv("EPUB_CHAPTER_WORDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			log.Printf("warning: invalid value for EPUB_CHAPTER_WORDS, using default %d", cfg.EPUB.ChapterWords)
		} else {
			cfg.EPUB.ChapterWords = n
		}
	}
	if v := os.Getenv("OUTPUT_DIR"); v != "" {
		cfg.EPUB.OutputDir = v
	}

	if v := os.Getenv("EPUB_CLEANUP_ENABLED"); v != "" {
		cfg.Cleanup.Enabled = strings.ToLower(v) == "true" || v == "1"
	}
	if v := os.Getenv("EPUB_RETENTION_HOURS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			log.Printf("warning: invalid value for EPUB_RETENTION_HOURS, using default %d", cfg.Cleanup.RetentionHours)
		} else {
			cfg.Cleanup.RetentionHours = n
		}
	}
	if v := os.Getenv("EPUB_CLEANUP_INTERVAL_HOURS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			log.Printf("warning: invalid value for EPUB_CLEANUP_INTERVAL_HOURS, using default %d", cfg.Cleanup.IntervalHours)
		} else {
			cfg.Cleanup.IntervalHours = n
		}
	}

	if v := os.Getenv("BASIC_AUTH"); v != "" {
		cfg.Security.BasicAuth = v
	}
	if v := os.Getenv("ALLOWED_HOSTS"); v != "" {
		var hosts []string
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
		cfg.Security.AllowedHosts = hosts
	}

	if v := os.Getenv("TRACING_ENABLED"); v != "" {
		cfg.Tracing.Enabled = strings.ToLower(v) == "true" || v == "1"
	}
	if v := os.Getenv("TRACING_SERVICE_NAME"); v != "" {
		cfg.Tracing.ServiceName = v
	}
	if v := os.Getenv("TRACING_CONSOLE_EXPORTER"); v != "" {
		cfg.Tracing.ConsoleExporter = strings.ToLower(v) == "true" || v == "1"
	}

	if v := os.Getenv("METRICS_ENABLED"); v != "" {
		cfg.Metrics.Enabled = strings.ToLower(v) == "true" || v == "1"
	}
	if v := os.Getenv("METRICS_PATH"); v != "" {
		cfg.Metrics.Path = v
	}

	return nil
}

func (c *Config) String() string {
	// Copy AllowedHosts so the display copy can't mutate the original slice.
	displayCfg := *c
	if len(c.Security.AllowedHosts) > 0 {
		displayCfg.Security.AllowedHosts = make([]string, len(c.Security.AllowedHosts))
		copy(displayCfg.Security.AllowedHosts, c.Security.AllowedHosts)
	}
	if displayCfg.Security.BasicAuth != "" {
		displayCfg.Security.BasicAuth = "***"
	}

	data, err := yaml.Marshal(displayCfg)
	if err != nil {
		return fmt.Sprintf("config error: %v", err)
	}
	return string(data)
}
