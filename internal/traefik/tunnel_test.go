package traefik

import (
	"os"
	"strings"
	"testing"

	"github.com/heroku-examples/dyno-proxy/internal/config"
)

func TestRenderTunnelRoute(t *testing.T) {
	render := func(m config.RouteModel) string {
		t.Helper()
		m.DefaultServiceURL = "http://localhost:8889"
		out, err := Render(m, Options{OutputDir: t.TempDir(), Port: "8888"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out.DynamicConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	got := render(config.RouteModel{TunnelURL: "http://127.0.0.1:4000", TunnelPathPrefix: "/.dyno-proxy/tunnel"})
	for _, want := range []string{"PathPrefix(`/.dyno-proxy/tunnel`)", "http://127.0.0.1:4000"} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered config is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(render(config.RouteModel{}), "tunnel") {
		t.Error("tunnel route rendered without a broker")
	}
}
