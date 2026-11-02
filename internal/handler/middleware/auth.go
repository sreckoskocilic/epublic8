package middleware

import (
	"crypto/subtle"
	"encoding/base64"
	"log"
	"net/http"
	"strings"

	"epublic8/internal/config"
	"golang.org/x/crypto/bcrypt"
)

func BasicAuth(cfg *config.SecurityConfig, next http.Handler) http.Handler {
	if cfg.BasicAuth == "" {
		return next
	}

	parts := strings.SplitN(cfg.BasicAuth, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		log.Fatalf("FATAL: malformed BASIC_AUTH config (expected 'username:password'); refusing to start with authentication disabled")
	}

	username := parts[0]
	passwordOrHash := parts[1]

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="restricted"`)
			http.Error(w, "authorization required", http.StatusUnauthorized)
			return
		}

		if !strings.HasPrefix(auth, "Basic ") {
			w.Header().Set("WWW-Authenticate", `Basic realm="restricted"`)
			http.Error(w, "invalid authorization header", http.StatusUnauthorized)
			return
		}

		encoded := strings.TrimPrefix(auth, "Basic ")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="restricted"`)
			http.Error(w, "invalid authorization header", http.StatusUnauthorized)
			return
		}

		credParts := strings.SplitN(string(decoded), ":", 2)
		if len(credParts) != 2 {
			w.Header().Set("WWW-Authenticate", `Basic realm="restricted"`)
			http.Error(w, "invalid credentials", http.StatusUnauthorized)
			return
		}

		providedUser := credParts[0]
		providedPass := credParts[1]

		if subtle.ConstantTimeCompare([]byte(username), []byte(providedUser)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="restricted"`)
			http.Error(w, "invalid credentials", http.StatusUnauthorized)
			return
		}

		var passwordOK bool
		if strings.HasPrefix(passwordOrHash, "$2a$") || strings.HasPrefix(passwordOrHash, "$2b$") || strings.HasPrefix(passwordOrHash, "$2y$") {
			passwordOK = bcrypt.CompareHashAndPassword([]byte(passwordOrHash), []byte(providedPass)) == nil
		} else {
			passwordOK = subtle.ConstantTimeCompare([]byte(passwordOrHash), []byte(providedPass)) == 1
		}
		if !passwordOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="restricted"`)
			http.Error(w, "invalid credentials", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}
