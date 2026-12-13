package middleware

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"api-gateway/internal/config"
	"api-gateway/internal/redis"
	"github.com/go-redis/redis_rate/v10"
)

type RateLimiter struct {
	limiter *redis_rate.Limiter
	cfg     *config.Config
}

func NewRateLimiter(rdb *redis.Client, cfg *config.Config) *RateLimiter {
	client := rdb.GetClient()
	if client == nil {
		return &RateLimiter{limiter: nil, cfg: cfg}
	}
	return &RateLimiter{
		limiter: redis_rate.NewLimiter(client),
		cfg:     cfg,
	}
}

// Limit aplica rate limiting con clave basada en usuario (si está autenticado) o IP resuelta de forma segura
func (rl *RateLimiter) Limit(rateLimit redis_rate.Limit) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rl.limiter == nil {
				// Degradación elegante si Redis no está activo
				next.ServeHTTP(w, r)
				return
			}

			// Clave determinada: prioridad Usuario autenticado en contexto, fallback a IP confiable
			key := ""
			if user := GetUserFromContext(r.Context()); user != nil && user.Email != "" {
				key = fmt.Sprintf("rate_limit:user:%s", user.Email)
			} else {
				ip := resolveClientIP(r, rl.cfg)
				key = fmt.Sprintf("rate_limit:ip:%s", ip)
			}

			res, err := rl.limiter.Allow(r.Context(), key, rateLimit)
			if err != nil {
				// Fallback elegante en fallo de Redis sin bloquear peticiones legítimas
				next.ServeHTTP(w, r)
				return
			}

			if res.Allowed == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail":"Límite de peticiones excedido [E-07]"}`))
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// resolveClientIP determina la IP del cliente siguiendo prioridad:
// 1. Canal BFF confiable (X-Bff-Trust-Secret + X-Forwarded-Client-Ip válida)
// 2. Proxies confiables (TRUSTED_PROXY_HOPS posiciones desde la derecha en X-Forwarded-For)
// 3. Fallback directo (r.RemoteAddr)
func resolveClientIP(r *http.Request, cfg *config.Config) string {
	if cfg != nil && cfg.IsTrustedBffSecret(r.Header.Get("X-Bff-Trust-Secret")) {
		if ip := parseValidIP(r.Header.Get("X-Forwarded-Client-Ip")); ip != "" {
			return ip
		}
	}

	if cfg != nil && cfg.TrustedProxyHops > 0 {
		xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
		if xff != "" {
			parts := strings.Split(xff, ",")
			idx := len(parts) - cfg.TrustedProxyHops
			if idx >= 0 && idx < len(parts) {
				if ip := parseValidIP(parts[idx]); ip != "" {
					return ip
				}
			}
		}
	}

	if ip := parseValidIP(r.RemoteAddr); ip != "" {
		return ip
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func parseValidIP(raw string) string {
	if strings.ContainsAny(raw, "\r\n") {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		return ip.String()
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
	}
	return ""
}
