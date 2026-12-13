package config

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigParsing(t *testing.T) {
	os.Setenv("PORT", "9000")
	os.Setenv("SECRET_KEY", "custom_secret")
	os.Setenv("DB_USER", "custom_user")
	os.Setenv("MICROSERVICES", `{"sales": {"url": "http://sales:8001", "api_key": "sales_key"}}`)
	defer func() {
		os.Unsetenv("PORT")
		os.Unsetenv("SECRET_KEY")
		os.Unsetenv("DB_USER")
		os.Unsetenv("MICROSERVICES")
	}()

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "9000", cfg.Port)
	assert.Equal(t, "custom_secret", cfg.SecretKey)
	assert.Equal(t, "custom_user", cfg.DBUser)

	require.Contains(t, cfg.Microservices, "sales")
	assert.Equal(t, "http://sales:8001", cfg.Microservices["sales"].URL)
	assert.Equal(t, "sales_key", cfg.Microservices["sales"].APIKey)
}

func TestConfigInvalidMicroservicesJSON(t *testing.T) {
	os.Setenv("MICROSERVICES", `{invalid-json`)
	defer os.Unsetenv("MICROSERVICES")

	_, err := Load()
	assert.Error(t, err)
}

func TestServiceConfigPartitionRules(t *testing.T) {
	// 1. Zero-trust / Deny by default: lista vacía deniega acceso
	emptySvc := ServiceConfig{
		URL:    "http://backend:8000",
		APIKey: "key",
	}
	assert.False(t, emptySvc.IsClientAllowed("app-comensales"))
	assert.False(t, emptySvc.IsClientAllowed(""))

	// 2. Lista blanca específica
	restrictedSvc := ServiceConfig{
		URL:            "http://backend:8000",
		APIKey:         "key",
		AllowedClients: []string{"app-staff", "app-pos"},
		RequiredRoles:  []string{"ADMIN"},
	}
	assert.True(t, restrictedSvc.IsClientAllowed("app-staff"))
	assert.True(t, restrictedSvc.IsClientAllowed("app-pos"))
	assert.False(t, restrictedSvc.IsClientAllowed("app-comensales"))
	assert.False(t, restrictedSvc.IsClientAllowed(""))

	// Rol permitido vs denegado
	assert.True(t, restrictedSvc.IsRoleAllowed("ADMIN"))
	assert.True(t, restrictedSvc.IsRoleAllowed("admin")) // Case-insensitive
	assert.False(t, restrictedSvc.IsRoleAllowed("USER"))

	// 3. Comodín ("*"): permite cualquier cliente
	wildcardSvc := ServiceConfig{
		URL:            "http://backend:8000",
		APIKey:         "key",
		AllowedClients: []string{"*"},
	}
	assert.True(t, wildcardSvc.IsClientAllowed("app-comensales"))
	assert.True(t, wildcardSvc.IsClientAllowed("cualquier-cliente"))
}

func TestConfigPassthroughHeadersParsing(t *testing.T) {
	os.Setenv("PORT", "8000")
	os.Setenv("SECRET_KEY", "test-secret")
	os.Setenv("MICROSERVICES", `{
		"reservas": {
			"url": "http://localhost:4000",
			"api_key": "key-123",
			"allowed_clients": ["reservas-web"],
			"passthrough_headers": ["X-Restaurant-Id", "X-Timezone"]
		}
	}`)
	defer func() {
		os.Unsetenv("PORT")
		os.Unsetenv("SECRET_KEY")
		os.Unsetenv("MICROSERVICES")
	}()

	cfg, err := Load()
	require.NoError(t, err)
	require.Contains(t, cfg.Microservices, "reservas")
	svc := cfg.Microservices["reservas"]
	assert.Equal(t, []string{"X-Restaurant-Id", "X-Timezone"}, svc.PassthroughHeaders)
}

func TestServiceConfigPassthroughHeaders(t *testing.T) {
	svc := ServiceConfig{
		URL:                "http://localhost:4000",
		AllowedClients:     []string{"*"},
		PassthroughHeaders: []string{"X-Restaurant-Id", "X-Branch-ID"},
	}

	// 1. Cabeceras permitidas (evaluación case-insensitive)
	assert.True(t, svc.IsHeaderPassthroughAllowed("X-Restaurant-Id"))
	assert.True(t, svc.IsHeaderPassthroughAllowed("x-restaurant-id"))
	assert.True(t, svc.IsHeaderPassthroughAllowed("X-RESTAURANT-ID"))
	assert.True(t, svc.IsHeaderPassthroughAllowed("x-branch-id"))
	assert.True(t, svc.IsHeaderPassthroughAllowed("X-Branch-ID"))

	// 2. Cabeceras no permitidas
	assert.False(t, svc.IsHeaderPassthroughAllowed("X-Staff-Role"))
	assert.False(t, svc.IsHeaderPassthroughAllowed("X-Custom-Hack"))
	assert.False(t, svc.IsHeaderPassthroughAllowed(""))

	// 3. Microservicio sin passthrough_headers -> false para cualquier cabecera
	emptySvc := ServiceConfig{
		URL:            "http://localhost:4000",
		AllowedClients: []string{"*"},
	}
	assert.False(t, emptySvc.IsHeaderPassthroughAllowed("X-Restaurant-Id"))
}

func TestServiceConfigCaseInsensitiveRoles(t *testing.T) {
	// Requerido en minúscula ("user"), usuario con mayúscula ("USER")
	svcLower := ServiceConfig{
		RequiredRoles: []string{"user"},
	}
	assert.True(t, svcLower.IsRoleAllowed("USER"))
	assert.True(t, svcLower.IsRoleAllowed("user"))
	assert.True(t, svcLower.IsRoleAllowed("User"))
	assert.False(t, svcLower.IsRoleAllowed("admin"))

	// Requerido en mayúscula ("ADMIN"), usuario con minúscula ("admin")
	svcUpper := ServiceConfig{
		RequiredRoles: []string{"ADMIN"},
	}
	assert.True(t, svcUpper.IsRoleAllowed("admin"))
	assert.True(t, svcUpper.IsRoleAllowed("ADMIN"))
	assert.False(t, svcUpper.IsRoleAllowed("user"))
}

func TestConfigHTTPTimeoutsAndAllowedOrigins(t *testing.T) {
	// 1. Valores por defecto de timeouts
	os.Unsetenv("HTTP_READ_TIMEOUT")
	os.Unsetenv("HTTP_WRITE_TIMEOUT")
	os.Unsetenv("HTTP_IDLE_TIMEOUT")
	os.Unsetenv("ORIGIN")

	cfgDefault, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 15*time.Second, cfgDefault.HTTPReadTimeout)
	assert.Equal(t, 60*time.Second, cfgDefault.HTTPWriteTimeout)
	assert.Equal(t, 60*time.Second, cfgDefault.HTTPIdleTimeout)
	assert.Equal(t, []string{"*"}, cfgDefault.AllowedOrigins())

	// 2. Sobreescritura mediante variables de entorno (ORIGIN en formato JSON Array)
	os.Setenv("HTTP_READ_TIMEOUT", "25")
	os.Setenv("HTTP_WRITE_TIMEOUT", "120")
	os.Setenv("HTTP_IDLE_TIMEOUT", "90")
	os.Setenv("ORIGIN", `["https://app1.com/", "https://app2.com", ""]`)
	defer func() {
		os.Unsetenv("HTTP_READ_TIMEOUT")
		os.Unsetenv("HTTP_WRITE_TIMEOUT")
		os.Unsetenv("HTTP_IDLE_TIMEOUT")
		os.Unsetenv("ORIGIN")
	}()

	cfgCustom, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 25*time.Second, cfgCustom.HTTPReadTimeout)
	assert.Equal(t, 120*time.Second, cfgCustom.HTTPWriteTimeout)
	assert.Equal(t, 90*time.Second, cfgCustom.HTTPIdleTimeout)
	assert.Equal(t, []string{"https://app1.com", "https://app2.com"}, cfgCustom.AllowedOrigins())
}

func TestServiceConfigTimeout(t *testing.T) {
	// 1. Sin timeout_seconds configurado -> Default 15s
	defaultSvc := ServiceConfig{URL: "http://localhost:4000"}
	assert.Equal(t, 15*time.Second, defaultSvc.Timeout())

	// 2. Valor negativo o cero -> Fallback seguro a 15s
	zeroSvc := ServiceConfig{URL: "http://localhost:4000", TimeoutSeconds: -5}
	assert.Equal(t, 15*time.Second, zeroSvc.Timeout())

	// 3. Parseo desde JSON MICROSERVICES con timeout_seconds personalizado
	os.Setenv("MICROSERVICES", `{
		"reservas": {"url": "http://localhost:4000", "allowed_clients": ["*"]},
		"asistente-citas": {"url": "http://localhost:8005", "allowed_clients": ["*"], "timeout_seconds": 60}
	}`)
	defer os.Unsetenv("MICROSERVICES")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 15*time.Second, cfg.Microservices["reservas"].Timeout())
	assert.Equal(t, 60*time.Second, cfg.Microservices["asistente-citas"].Timeout())
}

func TestServiceConfigPublicPathsGranularAndCacheAndRateLimit(t *testing.T) {
	// 1. Reglas granulares en public_paths (método HTTP opcional y coincidencia exacta con $)
	svc := ServiceConfig{
		URL:            "http://localhost:4000",
		AllowedClients: []string{"reservasmanager"},
		PublicPaths: []string{
			"/api/v1/marketplace",
			"POST /api/v1/reservations",
			"/api/v1/reservations/manage",
			"GET /api/v1/restaurants$",
		},
	}

	assert.True(t, svc.IsRequestPublic("GET", "api/v1/marketplace/cities"))
	assert.True(t, svc.IsRequestPublic("POST", "api/v1/reservations"))
	assert.False(t, svc.IsRequestPublic("GET", "api/v1/reservations/my"))
	assert.False(t, svc.IsRequestPublic("GET", "api/v1/reservations/restaurant"))
	assert.False(t, svc.IsRequestPublic("PATCH", "api/v1/reservations/123/status"))
	assert.True(t, svc.IsRequestPublic("GET", "api/v1/reservations/manage/tok_123"))
	assert.True(t, svc.IsRequestPublic("PATCH", "api/v1/reservations/manage/tok_123/cancel"))
	assert.True(t, svc.IsRequestPublic("GET", "api/v1/restaurants"))
	assert.False(t, svc.IsRequestPublic("GET", "api/v1/restaurants/admin"))
	assert.False(t, svc.IsRequestPublic("GET", "api/v1/restaurants/me"))
	assert.False(t, svc.IsRequestPublic("POST", "api/v1/restaurants"))

	// 2. CacheTTL opt-in (default 0s = desactivado)
	assert.Equal(t, time.Duration(0), svc.CacheTTL())
	cachedSvc := ServiceConfig{URL: "http://localhost:4000", CacheTTLSeconds: 45}
	assert.Equal(t, 45*time.Second, cachedSvc.CacheTTL())

	// 3. ProxyRateLimitPerMinute (default 300 y configurable por env)
	var nilCfg *Config
	assert.Equal(t, 300, nilCfg.ProxyRateLimitPerMinute())
	emptyCfg := &Config{}
	assert.Equal(t, 300, emptyCfg.ProxyRateLimitPerMinute())

	os.Unsetenv("RATE_LIMIT_PROXY_PER_MINUTE")
	cfgDefault, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 300, cfgDefault.ProxyRateLimitPerMinute())

	os.Setenv("RATE_LIMIT_PROXY_PER_MINUTE", "450")
	os.Setenv("MICROSERVICES", `{"reservas":{"url":"http://localhost:4000","allowed_clients":["*"],"cache_ttl_seconds":30}}`)
	defer func() {
		os.Unsetenv("RATE_LIMIT_PROXY_PER_MINUTE")
		os.Unsetenv("MICROSERVICES")
	}()

	cfgCustom, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 450, cfgCustom.ProxyRateLimitPerMinute())
	assert.Equal(t, 30*time.Second, cfgCustom.Microservices["reservas"].CacheTTL())
}

func TestConfigBffTrustSecretsAndTrustedProxyHops(t *testing.T) {
	// 1. Valores por defecto cuando no están configuradas
	os.Unsetenv("BFF_TRUST_SECRET")
	os.Unsetenv("TRUSTED_PROXY_HOPS")
	cfgDefault, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfgDefault.BffTrustSecrets)
	assert.Equal(t, 0, cfgDefault.TrustedProxyHops)
	assert.False(t, cfgDefault.IsTrustedBffSecret("cualquier-secreto"))

	// 2. JSON array con múltiples claves (rotación / múltiples BFFs) + espacios vacíos ignorados
	os.Setenv("BFF_TRUST_SECRET", `["clave_uno", " clave_dos ", ""]`)
	os.Setenv("TRUSTED_PROXY_HOPS", "1")
	defer func() {
		os.Unsetenv("BFF_TRUST_SECRET")
		os.Unsetenv("TRUSTED_PROXY_HOPS")
	}()

	cfgArray, err := Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"clave_uno", "clave_dos"}, cfgArray.BffTrustSecrets)
	assert.Equal(t, 1, cfgArray.TrustedProxyHops)
	assert.True(t, cfgArray.IsTrustedBffSecret("clave_uno"))
	assert.True(t, cfgArray.IsTrustedBffSecret("clave_dos"))
	assert.False(t, cfgArray.IsTrustedBffSecret("clave_incorrecta"))
	assert.False(t, cfgArray.IsTrustedBffSecret(""))

	// 3. String único sin corchetes NO debe dividirse por comas
	os.Setenv("BFF_TRUST_SECRET", "clave,con,coma")
	os.Setenv("TRUSTED_PROXY_HOPS", "-3")
	cfgSingle, err := Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"clave,con,coma"}, cfgSingle.BffTrustSecrets)
	assert.Equal(t, 0, cfgSingle.TrustedProxyHops, "Valores negativos de TRUSTED_PROXY_HOPS deben limitarse a 0")
	assert.True(t, cfgSingle.IsTrustedBffSecret("clave,con,coma"))
	assert.False(t, cfgSingle.IsTrustedBffSecret("clave"))

	// 4. JSON array malformado debe retornar error en Load()
	os.Setenv("BFF_TRUST_SECRET", `["sin-cerrar`)
	_, errInvalid := Load()
	assert.Error(t, errInvalid)
}
