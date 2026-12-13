package middleware

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"api-gateway/internal/config"
	"api-gateway/internal/models"
	"api-gateway/internal/redis"
	"github.com/go-redis/redis_rate/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testMiniRedisRESP struct {
	ln     net.Listener
	mu     sync.Mutex
	counts map[string]int
}

func startTestMiniRedis(t *testing.T) (*testMiniRedisRESP, string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &testMiniRedisRESP{
		ln:     ln,
		counts: make(map[string]int),
	}
	go srv.acceptLoop()
	t.Cleanup(func() {
		_ = srv.ln.Close()
	})

	addr := ln.Addr().(*net.TCPAddr)
	return srv, "127.0.0.1", addr.Port
}

func (s *testMiniRedisRESP) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func readTestRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, _ := strconv.Atoi(line[1:])
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		szLine, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sz, _ := strconv.Atoi(strings.TrimRight(szLine, "\r\n")[1:])
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}

func (s *testMiniRedisRESP) handleConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		args, err := readTestRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			_, _ = c.Write([]byte("-ERR unknown command\r\n"))
		case "PING":
			_, _ = c.Write([]byte("+PONG\r\n"))
		case "EVALSHA":
			_, _ = c.Write([]byte("-NOSCRIPT No matching script. Please use EVAL.\r\n"))
		case "EVAL":
			rateKey := args[3]
			burst, _ := strconv.Atoi(args[4])
			if burst <= 0 {
				burst = 10
			}
			s.mu.Lock()
			s.counts[rateKey]++
			used := s.counts[rateKey]
			s.mu.Unlock()

			allowed := 1
			remaining := burst - used
			retryAfter := "-1"
			if used > burst {
				allowed = 0
				remaining = 0
				retryAfter = "60"
			}
			_, _ = fmt.Fprintf(
				c,
				"*4\r\n:%d\r\n:%d\r\n$%d\r\n%s\r\n$2\r\n60\r\n",
				allowed, remaining, len(retryAfter), retryAfter,
			)
		default:
			_, _ = c.Write([]byte("+OK\r\n"))
		}
	}
}

func (s *testMiniRedisRESP) KeysRecorded() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.counts))
	for k, v := range s.counts {
		out[k] = v
	}
	return out
}

func TestResolveClientIPSecurityRules(t *testing.T) {
	cfgZeroHops := &config.Config{
		BffTrustSecrets:  []string{"secreto-bff-1", "secreto-bff-2"},
		TrustedProxyHops: 0,
	}

	// 1. BFF confiable con primera clave y segunda clave -> usa X-Forwarded-Client-Ip
	reqBff1 := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqBff1.RemoteAddr = "100.64.12.34:51234"
	reqBff1.Header.Set("X-Bff-Trust-Secret", "secreto-bff-1")
	reqBff1.Header.Set("X-Forwarded-Client-Ip", "203.0.113.10")
	assert.Equal(t, "203.0.113.10", resolveClientIP(reqBff1, cfgZeroHops))

	reqBff2 := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqBff2.RemoteAddr = "100.64.12.34:51234"
	reqBff2.Header.Set("X-Bff-Trust-Secret", "secreto-bff-2")
	reqBff2.Header.Set("X-Forwarded-Client-Ip", "2001:db8::1")
	assert.Equal(t, "2001:db8::1", resolveClientIP(reqBff2, cfgZeroHops))

	// 2. Anti-Spoofing: secreto incorrecto o ausente -> ignora X-Forwarded-Client-Ip
	reqBadSecret := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqBadSecret.RemoteAddr = "198.51.100.77:43210"
	reqBadSecret.Header.Set("X-Bff-Trust-Secret", "secreto-falso")
	reqBadSecret.Header.Set("X-Forwarded-Client-Ip", "10.0.0.1")
	assert.Equal(t, "198.51.100.77", resolveClientIP(reqBadSecret, cfgZeroHops))

	// 3. IP malformada o CRLF en X-Forwarded-Client-Ip -> fallback a RemoteAddr
	reqMalformed := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqMalformed.RemoteAddr = "100.64.12.34:51234"
	reqMalformed.Header.Set("X-Bff-Trust-Secret", "secreto-bff-1")
	reqMalformed.Header.Set("X-Forwarded-Client-Ip", "not-an-ip")
	assert.Equal(t, "100.64.12.34", resolveClientIP(reqMalformed, cfgZeroHops))

	reqCRLF := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqCRLF.RemoteAddr = "100.64.12.34:51234"
	reqCRLF.Header.Set("X-Bff-Trust-Secret", "secreto-bff-1")
	reqCRLF.Header.Set("X-Forwarded-Client-Ip", "1.2.3.4\r\nX-Evil: 1")
	assert.Equal(t, "100.64.12.34", resolveClientIP(reqCRLF, cfgZeroHops))

	// 4. Anti-Spoofing con TRUSTED_PROXY_HOPS=0: ignora X-Forwarded-For, X-Real-IP y True-Client-IP
	reqSpoofHops0 := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqSpoofHops0.RemoteAddr = "203.0.113.55:9000"
	reqSpoofHops0.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2")
	reqSpoofHops0.Header.Set("X-Real-IP", "3.3.3.3")
	reqSpoofHops0.Header.Set("True-Client-IP", "4.4.4.4")
	assert.Equal(t, "203.0.113.55", resolveClientIP(reqSpoofHops0, cfgZeroHops))

	// 5. Proxy confiable con TRUSTED_PROXY_HOPS=1 y TRUSTED_PROXY_HOPS=2 (contando desde la derecha)
	cfgOneHop := &config.Config{TrustedProxyHops: 1}
	reqOneHop := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqOneHop.RemoteAddr = "10.0.0.5:1234"
	reqOneHop.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.50")
	assert.Equal(t, "198.51.100.50", resolveClientIP(reqOneHop, cfgOneHop))

	cfgTwoHops := &config.Config{TrustedProxyHops: 2}
	reqTwoHops := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqTwoHops.RemoteAddr = "10.0.0.5:1234"
	reqTwoHops.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.50, 10.0.0.1")
	assert.Equal(t, "198.51.100.50", resolveClientIP(reqTwoHops, cfgTwoHops))
}

func TestRateLimiterTrustedBffIsolationAndAntiSpoofing(t *testing.T) {
	miniSrv, host, port := startTestMiniRedis(t)
	cfg := &config.Config{
		RedisHost:        host,
		RedisPort:        port,
		BffTrustSecrets:  []string{"clave-bff-1", "clave-bff-2"},
		TrustedProxyHops: 0,
	}
	rdb := redis.NewClient(cfg)
	t.Cleanup(func() {
		_ = rdb.Close()
	})

	rl := NewRateLimiter(rdb, cfg)
	handler := rl.Limit(redis_rate.PerMinute(10))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))

	const sharedBffAddr = "100.64.12.34:51234"

	// 1. Visitante A hace 10 peticiones y la #11 cae en 429 [E-07]
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
		req.RemoteAddr = sharedBffAddr
		req.Header.Set("X-Bff-Trust-Secret", "clave-bff-2")
		req.Header.Set("X-Forwarded-Client-Ip", "203.0.113.10")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	}

	reqA11 := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqA11.RemoteAddr = sharedBffAddr
	reqA11.Header.Set("X-Bff-Trust-Secret", "clave-bff-2")
	reqA11.Header.Set("X-Forwarded-Client-Ip", "203.0.113.10")
	recA11 := httptest.NewRecorder()
	handler.ServeHTTP(recA11, reqA11)
	assert.Equal(t, http.StatusTooManyRequests, recA11.Code)
	assert.Contains(t, recA11.Body.String(), "[E-07]")

	// 2. Visitante B legítimo desde la misma IP del BFF NO queda bloqueado
	reqB := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqB.RemoteAddr = sharedBffAddr
	reqB.Header.Set("X-Bff-Trust-Secret", "clave-bff-1")
	reqB.Header.Set("X-Forwarded-Client-Ip", "198.51.100.99")
	recB := httptest.NewRecorder()
	handler.ServeHTTP(recB, reqB)
	assert.Equal(t, http.StatusOK, recB.Code, "Visitante B legítimo detrás del BFF no debe ser bloqueado por Visitante A")

	// 3. Atacante directo que rota X-Forwarded-Client-Ip sin secreto válido queda bloqueado al intento #11 sobre su RemoteAddr real
	for i := 1; i <= 10; i++ {
		reqAttacker := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
		reqAttacker.RemoteAddr = "192.0.2.44:40000"
		reqAttacker.Header.Set("X-Bff-Trust-Secret", "secreto-invalido")
		reqAttacker.Header.Set("X-Forwarded-Client-Ip", fmt.Sprintf("198.18.0.%d", i))
		reqAttacker.Header.Set("X-Forwarded-For", fmt.Sprintf("198.19.0.%d", i))
		recAttacker := httptest.NewRecorder()
		handler.ServeHTTP(recAttacker, reqAttacker)
		require.Equal(t, http.StatusOK, recAttacker.Code)
	}
	reqAttacker11 := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqAttacker11.RemoteAddr = "192.0.2.44:40001"
	reqAttacker11.Header.Set("X-Forwarded-Client-Ip", "198.18.0.99")
	recAttacker11 := httptest.NewRecorder()
	handler.ServeHTTP(recAttacker11, reqAttacker11)
	assert.Equal(t, http.StatusTooManyRequests, recAttacker11.Code)

	// 4. Usuario autenticado sigue usando rate_limit:user:<email>
	reqUser := httptest.NewRequest(http.MethodGet, "/reservas/api/v1/reservations/my", nil)
	reqUser.RemoteAddr = sharedBffAddr
	reqUser = reqUser.WithContext(context.WithValue(reqUser.Context(), UserContextKey, &models.User{
		ID:    "u-1",
		Email: "cliente@ejemplo.com",
		Role:  "user",
	}))
	recUser := httptest.NewRecorder()
	handler.ServeHTTP(recUser, reqUser)
	assert.Equal(t, http.StatusOK, recUser.Code)

	recorded := miniSrv.KeysRecorded()
	assert.Contains(t, recorded, "rate:rate_limit:ip:203.0.113.10")
	assert.Contains(t, recorded, "rate:rate_limit:ip:198.51.100.99")
	assert.Contains(t, recorded, "rate:rate_limit:ip:192.0.2.44")
	assert.Contains(t, recorded, "rate:rate_limit:user:cliente@ejemplo.com")
}
