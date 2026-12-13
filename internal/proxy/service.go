package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"time"

	"api-gateway/internal/config"
	"api-gateway/internal/models"
	"api-gateway/internal/redis"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
)

// Máximo tamaño de respuesta a almacenar en caché de Redis (1 MB) para prevenir OOM (Solución Vulnerabilidad 1)
const MaxCacheableBodySize = 1024 * 1024

// Cabeceras hop-by-hop y de transporte que deben eliminarse
var hopByHopHeaders = map[string]bool{
	"host":                true,
	"content-length":      true,
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"trailers":            true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// Cabeceras reservadas de autoridad que son propiedad exclusiva del API Gateway
// y JAMÁS pueden ser enviadas o suplantadas por el cliente (incluso si estuvieran en passthrough_headers)
var reservedAuthorityHeaders = map[string]bool{
	"x-internal-api-key":    true,
	"x-user-id":             true,
	"x-user-email":          true,
	"x-user-role":           true,
	"x-scopes":              true,
	"x-request-id":          true,
	"x-bff-trust-secret":    true,
	"x-forwarded-client-ip": true,
}

// CachedResponse estructura para almacenar respuestas de peticiones GET en Redis
type CachedResponse struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
}

type Service struct {
	cfg   *config.Config
	redis *redis.Client
}

func NewService(cfg *config.Config, rdb *redis.Client) *Service {
	return &Service{
		cfg:   cfg,
		redis: rdb,
	}
}

// ForwardRequest procesa y redirige una petición HTTP hacia el microservicio correspondiente
func (s *Service) ForwardRequest(w http.ResponseWriter, r *http.Request, rawPath string, currentUser *models.User) {
	// 1. Sanitización de ruta contra ataques de Path Traversal
	prefix, subPath, err := s.sanitizePath(rawPath)
	if err != nil {
		log.Printf("[PROXY] [BAD_PATH] Ruta inválida o sospechosa '%s' | IP: %s | Error: %v", rawPath, r.RemoteAddr, err)
		http.Error(w, `{"detail":"Ruta de acceso inválida o no permitida [E-04]"}`, http.StatusBadRequest)
		return
	}

	serviceConfig, ok := s.cfg.Microservices[prefix]
	if !ok || serviceConfig.URL == "" {
		log.Printf("[PROXY] [SERVICE_NOT_FOUND] Microservicio no configurado para prefijo '%s' (Ruta: '%s') | IP: %s", prefix, rawPath, r.RemoteAddr)
		http.Error(w, `{"detail":"Recurso o servicio no encontrado [E-06]"}`, http.StatusNotFound)
		return
	}

	// 2. Particionamiento y aislamiento de clientes (Zero Trust / Deny by default)
	isPublic := serviceConfig.IsRequestPublic(r.Method, subPath)
	if !isPublic && currentUser == nil {
		log.Printf("[SECURITY] [UNAUTHORIZED] Intento de acceso a ruta privada '%s' en servicio '%s' sin sesión | IP: %s", subPath, prefix, r.RemoteAddr)
		http.Error(w, `{"detail":"No se pudieron validar las credenciales [E-08]"}`, http.StatusUnauthorized)
		return
	}

	clientID := ""
	role := ""
	if currentUser != nil {
		clientID = currentUser.ClientID
		role = currentUser.Role
	} else {
		clientID = strings.TrimSpace(r.Header.Get("X-Client-Id"))
	}

	if len(serviceConfig.AllowedClients) == 0 {
		log.Printf("[SECURITY] [ZERO_TRUST_DENIED] Microservicio '%s' no tiene allowed_clients configurados (Deny by default) | IP: %s", prefix, r.RemoteAddr)
		http.Error(w, `{"detail":"Acceso al recurso denegado [E-03]"}`, http.StatusForbidden)
		return
	}

	if !serviceConfig.IsClientAllowed(clientID) {
		log.Printf("[SECURITY] [CLIENT_DENIED] Cliente '%s' no autorizado para microservicio '%s' | IP: %s", clientID, prefix, r.RemoteAddr)
		http.Error(w, `{"detail":"Acceso al recurso denegado [E-03]"}`, http.StatusForbidden)
		return
	}

	if !isPublic && len(serviceConfig.RequiredRoles) > 0 && !serviceConfig.IsRoleAllowed(role) {
		log.Printf("[SECURITY] [ROLE_DENIED] Rol '%s' denegado para microservicio '%s' (requeridos: %v) | IP: %s", role, prefix, serviceConfig.RequiredRoles, r.RemoteAddr)
		http.Error(w, `{"detail":"Acceso al recurso denegado [E-03]"}`, http.StatusForbidden)
		return
	}

	targetURL, err := url.Parse(serviceConfig.URL)
	if err != nil {
		log.Printf("[PROXY] [CONFIG_ERROR] URL de microservicio '%s' inválida ('%s'): %v", prefix, serviceConfig.URL, err)
		http.Error(w, `{"detail":"Error interno del servidor [E-99]"}`, http.StatusInternalServerError)
		return
	}

	cacheTTL := serviceConfig.CacheTTL()
	useCache := r.Method == http.MethodGet && cacheTTL > 0

	// 3. Interceptación de Caché en Redis (opt-in por servicio) para peticiones GET particionadas por cliente, usuario y passthrough_headers (ADR-002)
	var cacheKey string
	if useCache {
		userIdentifier := ""
		if currentUser != nil {
			userIdentifier = currentUser.Email
		}
		headerPairs := extractPassthroughCachePairs(r.Header, serviceConfig.PassthroughHeaders)
		cacheKey = s.generateCacheKey(prefix, subPath, clientID, userIdentifier, r.URL.Query(), headerPairs...)
		var cached CachedResponse
		if s.redis.GetJSON(r.Context(), cacheKey, &cached) {
			for k, v := range cached.Headers {
				if strings.ToLower(k) != "content-length" {
					w.Header().Set(k, v)
				}
			}
			w.Header().Set("X-Cache", "HIT")
			w.WriteHeader(cached.StatusCode)
			_, _ = w.Write([]byte(cached.Body))
			return
		}
	}

	// 4. Configurar ReverseProxy con httputil
	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = targetURL.Scheme
			req.URL.Host = targetURL.Host

			// Construir la ruta de destino sin duplicar slashes
			targetBasePath := strings.TrimRight(targetURL.Path, "/")
			if subPath != "" {
				req.URL.Path = targetBasePath + "/" + subPath
			} else {
				req.URL.Path = targetBasePath
			}
			req.URL.RawQuery = r.URL.RawQuery

			// =========================================================================
			// Saneamiento de Cabeceras Anti-Spoofing en 3 Fases (SPEC_API_GATEWAY_AUTH)
			// =========================================================================

			// FASE 1 y FASE 2: Purgado de hop-by-hop, cabeceras reservadas y X-* no autorizadas
			for k := range req.Header {
				lowerK := strings.ToLower(strings.TrimSpace(k))

				// Purgar cabeceras hop-by-hop
				if hopByHopHeaders[lowerK] {
					req.Header.Del(k)
					continue
				}

				// Fase 2: Blindaje inmutable de cabeceras de autoridad
				// (Incluso si estuvieran por error en passthrough_headers, el cliente jamás puede suplantarlas)
				if reservedAuthorityHeaders[lowerK] {
					req.Header.Del(k)
					continue
				}

				// Fase 1: Toda cabecera que comience con X- debe eliminarse a menos que sea X-Client-Id o esté en passthrough_headers
				if strings.HasPrefix(lowerK, "x-") {
					if lowerK == "x-client-id" {
						// X-Client-Id se permite y será validada/reemplazada en Fase 3
						continue
					}
					if serviceConfig.IsHeaderPassthroughAllowed(lowerK) {
						// Limpiar valores contra inyección CRLF (\r, \n)
						vals := req.Header[k]
						req.Header.Del(k)
						for _, val := range vals {
							cleanVal := strings.ReplaceAll(strings.ReplaceAll(val, "\r", ""), "\n", "")
							req.Header.Add(k, cleanVal)
						}
					} else {
						req.Header.Del(k)
					}
				}
			}

			// FASE 3: Inyección Fidedigna hacia el Microservicio
			if serviceConfig.APIKey != "" {
				req.Header.Set("X-Internal-Api-Key", serviceConfig.APIKey)
			}

			// Inyectar X-Request-Id para distributed tracing (sanitizado contra CRLF)
			requestID := chimiddleware.GetReqID(r.Context())
			if requestID == "" {
				requestID = r.Header.Get("X-Request-Id")
			}
			requestID = strings.ReplaceAll(strings.ReplaceAll(requestID, "\r", ""), "\n", "")
			if requestID == "" {
				requestID = uuid.New().String()
			}
			req.Header.Set("X-Request-Id", requestID)
			w.Header().Set("X-Request-Id", requestID)

			// Inyectar cabeceras seguras de identidad del usuario y cliente aguas abajo
			if currentUser != nil {
				req.Header.Set("X-User-Id", currentUser.ID)
				req.Header.Set("X-User-Email", currentUser.Email)
				userRole := strings.ToLower(strings.TrimSpace(currentUser.Role))
				if userRole != models.RoleAdmin {
					userRole = models.RoleUser
				}
				req.Header.Set("X-User-Role", userRole)
				if currentUser.ClientID != "" {
					req.Header.Set("X-Client-Id", currentUser.ClientID)
				} else if clientID != "" {
					req.Header.Set("X-Client-Id", clientID)
				}
				if len(currentUser.Scopes) > 0 {
					req.Header.Set("X-Scopes", strings.Join(currentUser.Scopes, " "))
				}
			} else if clientID != "" {
				req.Header.Set("X-Client-Id", clientID)
			}
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, proxyErr error) {
			log.Printf("[PROXY ERROR] Fallo al comunicar con microservicio '%s': %v", prefix, proxyErr)
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusBadGateway)
			_, _ = rw.Write([]byte(`{"detail":"Error de comunicación con el servicio de destino [E-05]"}`))
		},
	}

	// 4. Si el caché GET está habilitado en el servicio, interceptar respuesta para cachear con límite seguro de memoria
	if useCache {
		proxy.ModifyResponse = func(resp *http.Response) error {
			resp.Header.Set("X-Cache", "MISS")
			if resp.StatusCode == http.StatusOK && cacheKey != "" {
				// Leer con límite de seguridad (máximo 1 MB) para prevenir OOM
				limitedReader := io.LimitReader(resp.Body, MaxCacheableBodySize+1)
				bodyBytes, err := io.ReadAll(limitedReader)
				if err == nil {
					// Restaurar el body original para que continúe el streaming al cliente
					resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))

					// Si no superó el límite máximo, guardar en Redis de forma asíncrona
					if len(bodyBytes) <= MaxCacheableBodySize {
						headersMap := make(map[string]string)
						for k, v := range resp.Header {
							headersMap[k] = strings.Join(v, ", ")
						}
						cachedObj := CachedResponse{
							StatusCode: resp.StatusCode,
							Headers:    headersMap,
							Body:       string(bodyBytes),
						}
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							defer cancel()
							s.redis.SetJSON(ctx, cacheKey, cachedObj, cacheTTL)
						}()
					}
				}
			}
			return nil
		}
	}

	// 5. Ejecutar reenvío con timeout configurable por microservicio
	userDisplay := "anónimo"
	if currentUser != nil {
		userDisplay = currentUser.Email
	}
	serviceTimeout := serviceConfig.Timeout()
	log.Printf("[PROXY] [FORWARD] %s /%s -> %s | Cliente: '%s' | Usuario: '%s' | Timeout: %s", r.Method, rawPath, targetURL.String(), clientID, userDisplay, serviceTimeout)

	proxyCtx, cancel := context.WithTimeout(r.Context(), serviceTimeout)
	defer cancel()
	proxy.ServeHTTP(w, r.WithContext(proxyCtx))
}

func (s *Service) sanitizePath(path string) (prefix, subPath string, err error) {
	unquoted, err := url.PathUnescape(path)
	if err != nil {
		return "", "", fmt.Errorf("ruta de acceso inválida")
	}

	if strings.Contains(unquoted, "\x00") {
		return "", "", fmt.Errorf("ruta de acceso inválida o no permitida")
	}

	clean := strings.Trim(unquoted, "/")
	if clean == "" {
		return "", "", fmt.Errorf("ruta de microservicio no especificada")
	}

	segments := strings.Split(clean, "/")
	var validSegments []string
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." || strings.HasPrefix(seg, "..") || strings.HasSuffix(seg, "..") {
			return "", "", fmt.Errorf("ruta de acceso inválida: intento de path traversal detectado")
		}
		validSegments = append(validSegments, seg)
	}

	if len(validSegments) == 0 {
		return "", "", fmt.Errorf("ruta de microservicio no especificada")
	}

	prefix = validSegments[0]
	if len(validSegments) > 1 {
		subPath = strings.Join(validSegments[1:], "/")
	}
	return prefix, subPath, nil
}

func extractPassthroughCachePairs(headers http.Header, allowed []string) []string {
	if len(allowed) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(allowed))
	normalized := make([]string, 0, len(allowed))
	for _, name := range allowed {
		clean := strings.ToLower(strings.TrimSpace(name))
		if clean != "" && !seen[clean] {
			seen[clean] = true
			normalized = append(normalized, clean)
		}
	}
	sort.Strings(normalized)

	pairs := make([]string, 0, len(normalized))
	for _, lowerName := range normalized {
		vals := headers.Values(lowerName)
		if len(vals) == 0 {
			continue
		}
		cleanVals := make([]string, 0, len(vals))
		for _, v := range vals {
			cleanVals = append(cleanVals, strings.TrimSpace(v))
		}
		sort.Strings(cleanVals)
		pairs = append(pairs, fmt.Sprintf("%s=%s", lowerName, strings.Join(cleanVals, ",")))
	}
	return pairs
}

func (s *Service) generateCacheKey(prefix, subPath, clientID, userIdentifier string, query url.Values, headerPairs ...string) string {
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var queryParts []string
	for _, k := range keys {
		vals := query[k]
		sort.Strings(vals)
		for _, v := range vals {
			queryParts = append(queryParts, fmt.Sprintf("%s=%s", k, v))
		}
	}
	queryStr := strings.Join(queryParts, "&")
	headerStr := strings.Join(headerPairs, "&")
	rawToHash := fmt.Sprintf("%s?%s|%s", subPath, queryStr, headerStr)

	h := sha256.New()
	h.Write([]byte(rawToHash))
	hashDigest := hex.EncodeToString(h.Sum(nil))

	if userIdentifier == "" {
		userIdentifier = "anon"
	}
	if clientID != "" {
		return fmt.Sprintf("proxy_cache:%s:%s:%s:%s", prefix, clientID, userIdentifier, hashDigest)
	}
	return fmt.Sprintf("proxy_cache:%s:%s:%s", prefix, userIdentifier, hashDigest)
}
