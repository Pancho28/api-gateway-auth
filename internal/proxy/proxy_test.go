package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"api-gateway/internal/config"
	"api-gateway/internal/models"
	"api-gateway/internal/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupTestProxy(t *testing.T, targetHandler http.HandlerFunc) (*Service, *httptest.Server, *config.Config) {
	backend := httptest.NewServer(targetHandler)

	cfg := &config.Config{
		RedisCacheTTL: 60 * time.Second,
		Microservices: map[string]config.ServiceConfig{
			"orders": {
				URL:             backend.URL,
				APIKey:          "secret-internal-key-123",
				AllowedClients:  []string{"client-app", "admin-portal"},
				CacheTTLSeconds: 60,
			},
			"unconfigured": {
				URL:    backend.URL,
				APIKey: "secret-internal-key-456",
				// AllowedClients vacío -> Zero Trust / Deny by default
			},
			"staff-only": {
				URL:            backend.URL,
				APIKey:         "secret-internal-key-789",
				AllowedClients: []string{"staff-pos"},
				RequiredRoles:  []string{"ADMIN"},
			},
		},
	}

	rdb := redis.NewClient(&config.Config{
		RedisHost: "localhost",
		RedisPort: 6379,
	})

	svc := NewService(cfg, rdb)
	return svc, backend, cfg
}

func TestProxyServicePathTraversalBlocked(t *testing.T) {
	svc, backend, _ := setupTestProxy(t, func(w http.ResponseWriter, r *http.Request) {})
	defer backend.Close()

	maliciousPaths := []string{
		"test/../admin",
		"test/%2e%2e/admin",
		"test/%2E%2E/admin",
		"test/./config",
		"test/%2e/config",
		"../test/api",
		"test/api/..%00",
		"",
		"/",
	}

	for _, malPath := range maliciousPaths {
		t.Run("Path:"+malPath, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/"+malPath, nil)
			rec := httptest.NewRecorder()

			svc.ForwardRequest(rec, req, malPath, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "Path malicioso debe ser rechazado con 400 Bad Request")
		})
	}
}

func TestSanitizePathNullByteDirect(t *testing.T) {
	svc, backend, _ := setupTestProxy(t, func(w http.ResponseWriter, r *http.Request) {})
	defer backend.Close()

	_, _, err := svc.sanitizePath("test/api/..\x00")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no permitida")
}

func TestProxyServiceNoServiceConfig(t *testing.T) {
	svc, backend, _ := setupTestProxy(t, func(w http.ResponseWriter, r *http.Request) {})
	defer backend.Close()

	req := httptest.NewRequest(http.MethodGet, "/unknown/resource", nil)
	rec := httptest.NewRecorder()

	svc.ForwardRequest(rec, req, "unknown/resource", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "Recurso o servicio no encontrado [E-06]")
}

func TestProxyServiceZeroTrustDenyByDefault(t *testing.T) {
	svc, backend, _ := setupTestProxy(t, func(w http.ResponseWriter, r *http.Request) {})
	defer backend.Close()

	currentUser := &models.User{
		ID:       "user-1",
		Email:    "test@test.com",
		Role:     "USER",
		ClientID: "client-app",
	}

	// 1. Servicio sin allowed_clients configurados -> 403 Forbidden
	req := httptest.NewRequest(http.MethodGet, "/unconfigured/items", nil)
	rec := httptest.NewRecorder()
	svc.ForwardRequest(rec, req, "unconfigured/items", currentUser)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "Acceso al recurso denegado [E-03]")

	// 2. Cliente no autorizado en lista blanca -> 403 Forbidden
	reqForbiddenClient := httptest.NewRequest(http.MethodGet, "/staff-only/dashboard", nil)
	recForbiddenClient := httptest.NewRecorder()
	svc.ForwardRequest(recForbiddenClient, reqForbiddenClient, "staff-only/dashboard", currentUser)
	assert.Equal(t, http.StatusForbidden, recForbiddenClient.Code)
	assert.Contains(t, recForbiddenClient.Body.String(), "Acceso al recurso denegado [E-03]")

	// 3. Rol no autorizado -> 403 Forbidden
	staffUserBadRole := &models.User{
		ID:       "user-2",
		Email:    "staff@test.com",
		Role:     "USER", // staff-only exige ADMIN
		ClientID: "staff-pos",
	}
	reqForbiddenRole := httptest.NewRequest(http.MethodGet, "/staff-only/dashboard", nil)
	recForbiddenRole := httptest.NewRecorder()
	svc.ForwardRequest(recForbiddenRole, reqForbiddenRole, "staff-only/dashboard", staffUserBadRole)
	assert.Equal(t, http.StatusForbidden, recForbiddenRole.Code)
	assert.Contains(t, recForbiddenRole.Body.String(), "Acceso al recurso denegado [E-03]")
}

func TestProxyServiceForwardAndHeaderHandling(t *testing.T) {
	var receivedHeaders http.Header

	svc, backend, _ := setupTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"order_id":123,"status":"created"}`))
	})
	defer backend.Close()

	req := httptest.NewRequest(http.MethodPost, "/orders/create", strings.NewReader(`{"item":"book"}`))
	req.Header.Set("Content-Type", "application/json")
	// Intento de spoofing por el cliente
	req.Header.Set("X-Internal-Api-Key", "spoofed-key")
	req.Header.Set("X-User-Role", "spoofed-role")
	req.Header.Set("X-Client-ID", "spoofed-client")
	req.Header.Set("X-Scopes", "spoofed-scope")

	currentUser := &models.User{
		ID:       "user-uuid-1",
		Email:    "client@test.com",
		Role:     "USER",
		ClientID: "client-app",
		Scopes:   []string{"orders:create", "orders:read"},
	}

	rec := httptest.NewRecorder()
	svc.ForwardRequest(rec, req, "orders/create", currentUser)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"order_id":123`)

	// Verificar inyección segura y saneamiento
	require.NotNil(t, receivedHeaders)
	assert.Equal(t, "secret-internal-key-123", receivedHeaders.Get("X-Internal-Api-Key"), "Debe inyectar la API Key interna legítima")
	assert.Equal(t, "user-uuid-1", receivedHeaders.Get("X-User-ID"), "Debe propagar el ID del usuario")
	assert.Equal(t, "client@test.com", receivedHeaders.Get("X-User-Email"), "Debe propagar el email del usuario")
	assert.Equal(t, "user", receivedHeaders.Get("X-User-Role"), "Debe propagar el rol legítimo sin spoofing")
	assert.Equal(t, "client-app", receivedHeaders.Get("X-Client-ID"), "Debe propagar el Client ID legítimo sin spoofing")
	assert.Equal(t, "orders:create orders:read", receivedHeaders.Get("X-Scopes"), "Debe propagar los scopes legítimos sin spoofing")
	assert.NotEmpty(t, receivedHeaders.Get("X-Request-Id"), "Debe propagar X-Request-Id para distributed tracing")
}

func TestProxyServiceCacheHitAndMiss(t *testing.T) {
	callCount := 0
	svc, backend, cfg := setupTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":"test-cache"}`))
	})
	defer backend.Close()

	currentUser := &models.User{
		ID:       "user-1",
		Email:    "client@test.com",
		Role:     "USER",
		ClientID: "client-app",
	}

	// Simulamos respuesta cacheada directamente en Redis si Redis está disponible
	ctx := context.Background()
	cacheKey := svc.generateCacheKey("orders", "items", "client-app", "client@test.com", nil)
	svc.redis.SetJSON(ctx, cacheKey, CachedResponse{
		StatusCode: http.StatusOK,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       `{"data":"cached-response"}`,
	}, cfg.RedisCacheTTL)

	// Petición GET
	req := httptest.NewRequest(http.MethodGet, "/orders/items", nil)
	rec := httptest.NewRecorder()

	svc.ForwardRequest(rec, req, "orders/items", currentUser)

	// Si Redis tiene la clave, retorna HIT
	if rec.Header().Get("X-Cache") == "HIT" {
		assert.Equal(t, `{"data":"cached-response"}`, rec.Body.String())
		assert.Equal(t, 0, callCount, "No debe tocar el backend en Cache Hit")
	} else {
		// Degradación elegante: el backend responde con X-Cache: MISS
		assert.Equal(t, "MISS", rec.Header().Get("X-Cache"))
		assert.Equal(t, 1, callCount)
	}
}

func TestProxyServiceAntiSpoofingAndPassthroughHeaders(t *testing.T) {
	var receivedHeaders http.Header

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer backend.Close()

	cfg := &config.Config{
		Microservices: map[string]config.ServiceConfig{
			"reservas": {
				URL:                backend.URL,
				APIKey:             "secret-reservas-key",
				AllowedClients:     []string{"reservas-web"},
				PassthroughHeaders: []string{"X-Restaurant-Id", "X-Timezone"},
			},
			"ventas": {
				URL:            backend.URL,
				APIKey:         "secret-ventas-key",
				AllowedClients: []string{"reservas-web"},
			},
			"rogue": {
				URL:                backend.URL,
				APIKey:             "secret-rogue-key",
				AllowedClients:     []string{"reservas-web"},
				PassthroughHeaders: []string{"X-User-Id", "X-Internal-Api-Key", "X-User-Role", "X-User-Email", "X-Scopes", "X-Request-Id"},
			},
		},
	}

	rdb := redis.NewClient(&config.Config{
		RedisHost: "localhost",
		RedisPort: 6379,
	})
	svc := NewService(cfg, rdb)

	currentUser := &models.User{
		ID:       "verified-user-uuid",
		Email:    "legit@restaurant.com",
		Role:     "user",
		ClientID: "reservas-web",
		Scopes:   []string{"reservas:read"},
	}

	// Caso 1: Cabeceras arbitrarias X-* (ej. X-Staff-Role, X-Custom-Hack) deben ser purgadas
	t.Run("Arbitrary X-* headers are stripped", func(t *testing.T) {
		receivedHeaders = nil
		req := httptest.NewRequest(http.MethodPost, "/reservas/menu", nil)
		req.Header.Set("X-Staff-Role", "RESTAURANT_ADMIN")
		req.Header.Set("X-Custom-Hack", "123")
		req.Header.Set("X-Injected-Header", "malicious")
		rec := httptest.NewRecorder()

		svc.ForwardRequest(rec, req, "reservas/menu", currentUser)
		assert.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, receivedHeaders)
		assert.Empty(t, receivedHeaders.Get("X-Staff-Role"), "Cabecera arbitraria X-Staff-Role debe ser eliminada")
		assert.Empty(t, receivedHeaders.Get("X-Custom-Hack"), "Cabecera arbitraria X-Custom-Hack debe ser eliminada")
		assert.Empty(t, receivedHeaders.Get("X-Injected-Header"), "Cabecera arbitraria X-Injected-Header debe ser eliminada")
	})

	// Caso 2: Cabeceras permitidas en passthrough_headers pasan intactas (case-insensitive)
	t.Run("Allowed passthrough headers are forwarded case-insensitively", func(t *testing.T) {
		receivedHeaders = nil
		req := httptest.NewRequest(http.MethodPost, "/reservas/tables", nil)
		req.Header.Set("x-restaurant-id", "rest-uuid-999")
		req.Header.Set("X-TIMEZONE", "America/Santiago")
		rec := httptest.NewRecorder()

		svc.ForwardRequest(rec, req, "reservas/tables", currentUser)
		assert.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, receivedHeaders)
		assert.Equal(t, "rest-uuid-999", receivedHeaders.Get("X-Restaurant-Id"), "X-Restaurant-Id debe pasar al microservicio")
		assert.Equal(t, "America/Santiago", receivedHeaders.Get("X-Timezone"), "X-Timezone debe pasar al microservicio")
	})

	// Caso 3: Cabeceras passthrough de un microservicio son bloqueadas en otro microservicio que no las tiene declaradas
	t.Run("Passthrough headers blocked on services without them", func(t *testing.T) {
		receivedHeaders = nil
		req := httptest.NewRequest(http.MethodPost, "/ventas/items", nil)
		req.Header.Set("X-Restaurant-Id", "rest-uuid-999")
		req.Header.Set("X-Timezone", "America/Santiago")
		rec := httptest.NewRecorder()

		svc.ForwardRequest(rec, req, "ventas/items", currentUser)
		assert.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, receivedHeaders)
		assert.Empty(t, receivedHeaders.Get("X-Restaurant-Id"), "X-Restaurant-Id debe ser bloqueada en ventas")
		assert.Empty(t, receivedHeaders.Get("X-Timezone"), "X-Timezone debe ser bloqueada en ventas")
	})

	// Caso 4: Blindaje inmutable de cabeceras de autoridad (Anti-Spoofing estricto)
	t.Run("Reserved authority headers cannot be spoofed even if in passthrough", func(t *testing.T) {
		receivedHeaders = nil
		req := httptest.NewRequest(http.MethodPost, "/rogue/action", nil)
		req.Header.Set("X-User-Id", "spoofed-uuid-attacker")
		req.Header.Set("X-Internal-Api-Key", "spoofed-api-key")
		req.Header.Set("X-User-Role", "ADMIN")
		req.Header.Set("X-User-Email", "attacker@evil.com")
		req.Header.Set("X-Scopes", "all:write")
		rec := httptest.NewRecorder()

		svc.ForwardRequest(rec, req, "rogue/action", currentUser)
		assert.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, receivedHeaders)
		assert.Equal(t, "verified-user-uuid", receivedHeaders.Get("X-User-Id"), "X-User-Id debe ser el del usuario verificado")
		assert.Equal(t, "secret-rogue-key", receivedHeaders.Get("X-Internal-Api-Key"), "X-Internal-Api-Key debe ser la configurada en el Gateway")
		assert.Equal(t, "user", receivedHeaders.Get("X-User-Role"), "X-User-Role debe ser el rol verificado del usuario")
		assert.Equal(t, "legit@restaurant.com", receivedHeaders.Get("X-User-Email"), "X-User-Email debe ser el email verificado")
		assert.Equal(t, "reservas:read", receivedHeaders.Get("X-Scopes"), "X-Scopes debe ser el verificado")
	})

	// Caso 5: Sanitización de inyección CRLF en valores de cabeceras passthrough
	t.Run("CRLF characters stripped from passthrough header values", func(t *testing.T) {
		receivedHeaders = nil
		req := httptest.NewRequest(http.MethodPost, "/reservas/tables", nil)
		req.Header["X-Restaurant-Id"] = []string{"rest-123\r\nInjected-Header: evil"}
		rec := httptest.NewRecorder()

		svc.ForwardRequest(rec, req, "reservas/tables", currentUser)
		assert.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, receivedHeaders)
		got := receivedHeaders.Get("X-Restaurant-Id")
		assert.NotContains(t, got, "\r")
		assert.NotContains(t, got, "\n")
		assert.Equal(t, "rest-123Injected-Header: evil", got)
	})
}

func TestProxyServicePerServiceTimeout(t *testing.T) {
	slowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case <-r.Context().Done():
			return
		}
	}))
	defer slowBackend.Close()

	cfg := &config.Config{
		RedisCacheTTL: 60 * time.Second,
		Microservices: map[string]config.ServiceConfig{
			"fast-svc": {
				URL:            slowBackend.URL,
				AllowedClients: []string{"*"},
				TimeoutSeconds: 1,
			},
			"slow-svc": {
				URL:            slowBackend.URL,
				AllowedClients: []string{"*"},
				TimeoutSeconds: 5,
			},
		},
	}

	svc := NewService(cfg, redis.NewInMemoryClient())
	user := &models.User{
		ID:       "user-1",
		Email:    "user@test.com",
		Role:     "user",
		ClientID: "web",
	}

	// 1. Microservicio con timeout de 1s y respuesta de 1.5s -> 502 [E-05]
	reqFast := httptest.NewRequest(http.MethodPost, "/fast-svc/chat", nil)
	recFast := httptest.NewRecorder()
	svc.ForwardRequest(recFast, reqFast, "fast-svc/chat", user)
	assert.Equal(t, http.StatusBadGateway, recFast.Code)
	assert.Contains(t, recFast.Body.String(), "E-05")

	// 2. Microservicio con timeout de 5s y respuesta de 1.5s -> 200 OK
	reqSlow := httptest.NewRequest(http.MethodPost, "/slow-svc/chat", nil)
	recSlow := httptest.NewRecorder()
	svc.ForwardRequest(recSlow, reqSlow, "slow-svc/chat", user)
	assert.Equal(t, http.StatusOK, recSlow.Code)
	assert.Contains(t, recSlow.Body.String(), `"ok":true`)
}

func TestProxyServiceOptInCacheAndPassthroughHeadersKey(t *testing.T) {
	callCount := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		restID := r.Header.Get("X-Restaurant-Id")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"restaurant":"` + restID + `","calls":` + strings.TrimSpace(string(rune('0'+callCount))) + `}`))
	}))
	defer backend.Close()

	cfg := &config.Config{
		RedisCacheTTL: 60 * time.Second,
		Microservices: map[string]config.ServiceConfig{
			"reservas-nocache": {
				URL:            backend.URL,
				AllowedClients: []string{"reservasmanager"},
				// CacheTTLSeconds omitido -> 0 (desactivado por defecto)
			},
			"reservas-cached": {
				URL:                backend.URL,
				AllowedClients:     []string{"reservasmanager"},
				PassthroughHeaders: []string{"X-Restaurant-Id"},
				CacheTTLSeconds:    60,
			},
		},
	}

	svc := NewService(cfg, redis.NewInMemoryClient())
	user := &models.User{
		ID:       "user-1",
		Email:    "staff@test.com",
		Role:     "user",
		ClientID: "reservasmanager",
	}

	// 1. Con CacheTTLSeconds = 0 (default), dos GET seguidos deben ir siempre al backend
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/reservas-nocache/api/v1/floor", nil)
		rec := httptest.NewRecorder()
		svc.ForwardRequest(rec, req, "reservas-nocache/api/v1/floor", user)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Header().Get("X-Cache"))
	}
	assert.Equal(t, 2, callCount, "Sin cache_ttl_seconds > 0, no debe cachear GET")

	// 2. Con CacheTTLSeconds = 60 y PassthroughHeaders, la clave separa por X-Restaurant-Id
	reqA1 := httptest.NewRequest(http.MethodGet, "/reservas-cached/api/v1/floor", nil)
	reqA1.Header.Set("X-Restaurant-Id", "rest-A")
	recA1 := httptest.NewRecorder()
	svc.ForwardRequest(recA1, reqA1, "reservas-cached/api/v1/floor", user)
	assert.Equal(t, "MISS", recA1.Header().Get("X-Cache"))
	assert.Contains(t, recA1.Body.String(), `"restaurant":"rest-A"`)

	// Esperar brevemente a la goroutine que escribe en Redis en memoria
	time.Sleep(30 * time.Millisecond)

	// Petición para rest-B NO debe recibir la respuesta cacheada de rest-A
	reqB1 := httptest.NewRequest(http.MethodGet, "/reservas-cached/api/v1/floor", nil)
	reqB1.Header.Set("X-Restaurant-Id", "rest-B")
	recB1 := httptest.NewRecorder()
	svc.ForwardRequest(recB1, reqB1, "reservas-cached/api/v1/floor", user)
	assert.Equal(t, "MISS", recB1.Header().Get("X-Cache"))
	assert.Contains(t, recB1.Body.String(), `"restaurant":"rest-B"`)
	assert.Equal(t, 4, callCount)

	// Segunda petición para rest-A sí debe ser HIT devolviendo rest-A
	reqA2 := httptest.NewRequest(http.MethodGet, "/reservas-cached/api/v1/floor", nil)
	reqA2.Header.Set("X-Restaurant-Id", "rest-A")
	recA2 := httptest.NewRecorder()
	svc.ForwardRequest(recA2, reqA2, "reservas-cached/api/v1/floor", user)
	assert.Equal(t, "HIT", recA2.Header().Get("X-Cache"))
	assert.Contains(t, recA2.Body.String(), `"restaurant":"rest-A"`)
	assert.Equal(t, 4, callCount, "HIT de rest-A no debe invocar al backend")
}

func TestProxyServicePublicPathsByMethodAndExactMatch(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer backend.Close()

	cfg := &config.Config{
		Microservices: map[string]config.ServiceConfig{
			"reservas": {
				URL:            backend.URL,
				AllowedClients: []string{"reservasmanager"},
				PublicPaths: []string{
					"POST /api/v1/reservations",
					"GET /api/v1/restaurants$",
				},
			},
		},
	}

	svc := NewService(cfg, redis.NewInMemoryClient())

	// POST público sin sesión -> 200 OK
	reqPost := httptest.NewRequest(http.MethodPost, "/reservas/api/v1/reservations", nil)
	reqPost.Header.Set("X-Client-Id", "reservasmanager")
	recPost := httptest.NewRecorder()
	svc.ForwardRequest(recPost, reqPost, "reservas/api/v1/reservations", nil)
	assert.Equal(t, http.StatusOK, recPost.Code)

	// GET /reservations/my sin sesión -> 401 [E-08]
	reqMy := httptest.NewRequest(http.MethodGet, "/reservas/api/v1/reservations/my", nil)
	reqMy.Header.Set("X-Client-Id", "reservasmanager")
	recMy := httptest.NewRecorder()
	svc.ForwardRequest(recMy, reqMy, "reservas/api/v1/reservations/my", nil)
	assert.Equal(t, http.StatusUnauthorized, recMy.Code)

	// GET /restaurants exacto sin sesión -> 200 OK
	reqRest := httptest.NewRequest(http.MethodGet, "/reservas/api/v1/restaurants", nil)
	reqRest.Header.Set("X-Client-Id", "reservasmanager")
	recRest := httptest.NewRecorder()
	svc.ForwardRequest(recRest, reqRest, "reservas/api/v1/restaurants", nil)
	assert.Equal(t, http.StatusOK, recRest.Code)

	// GET /restaurants/admin sin sesión -> 401 [E-08]
	reqAdmin := httptest.NewRequest(http.MethodGet, "/reservas/api/v1/restaurants/admin", nil)
	reqAdmin.Header.Set("X-Client-Id", "reservasmanager")
	recAdmin := httptest.NewRecorder()
	svc.ForwardRequest(recAdmin, reqAdmin, "reservas/api/v1/restaurants/admin", nil)
	assert.Equal(t, http.StatusUnauthorized, recAdmin.Code)
}

func TestProxyServiceStripsBffTrustHeadersEvenIfInPassthrough(t *testing.T) {
	var receivedHeaders http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	cfg := &config.Config{
		Microservices: map[string]config.ServiceConfig{
			"reservas": {
				URL:                backend.URL,
				APIKey:             "key-123",
				AllowedClients:     []string{"reservasmanager"},
				AllowAnonymous:     true,
				PassthroughHeaders: []string{"X-Bff-Trust-Secret", "X-Forwarded-Client-Ip", "X-Timezone"},
			},
		},
	}

	svc := NewService(cfg, redis.NewInMemoryClient())
	req := httptest.NewRequest(http.MethodGet, "/reservas/api/v1/marketplace", nil)
	req.Header.Set("X-Client-Id", "reservasmanager")
	req.Header.Set("X-Bff-Trust-Secret", "top-secret-bff")
	req.Header.Set("X-Forwarded-Client-Ip", "203.0.113.10")
	req.Header.Set("X-Timezone", "America/Bogota")

	rec := httptest.NewRecorder()
	svc.ForwardRequest(rec, req, "reservas/api/v1/marketplace", nil)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, receivedHeaders)
	assert.Empty(t, receivedHeaders.Get("X-Bff-Trust-Secret"), "X-Bff-Trust-Secret jamás debe llegar al microservicio")
	assert.Empty(t, receivedHeaders.Get("X-Forwarded-Client-Ip"), "X-Forwarded-Client-Ip jamás debe llegar al microservicio")
	assert.Equal(t, "America/Bogota", receivedHeaders.Get("X-Timezone"))
}
