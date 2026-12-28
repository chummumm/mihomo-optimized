package route

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outbound"
	"github.com/metacubex/mihomo/adapter/provider"
	C "github.com/metacubex/mihomo/constant"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
)

func TestHealthCheckProviderBypassesCachedProbe(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	proxies := []C.Proxy{adapter.NewProxy(outbound.NewDirect())}
	hc := provider.NewHealthCheck(proxies, server.URL, 1500, 30, true, nil)
	pd, err := provider.NewCompatibleProvider("test", proxies, hc)
	if err != nil {
		t.Fatal(err)
	}
	defer pd.Close()
	pd.HealthCheck()
	pd.HealthCheck()
	if n := requests.Load(); n != 1 {
		t.Fatalf("automatic probes sent %d requests, want 1", n)
	}

	req := httptest.NewRequest(http.MethodGet, "/providers/proxies/test/healthcheck", nil)
	req = req.WithContext(context.WithValue(req.Context(), CtxKeyProvider, pd))
	rec := httptest.NewRecorder()
	healthCheckProvider(rec, req)
	if rec.Code != http.StatusNoContent || requests.Load() != 2 {
		t.Fatalf("manual refresh returned status %d with %d total requests", rec.Code, requests.Load())
	}
}
