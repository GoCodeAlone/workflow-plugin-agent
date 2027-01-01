package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/mod/modfile"
)

func TestSecurityDependencyVersions(t *testing.T) {
	required := map[string]string{
		"github.com/GoCodeAlone/workflow":                                 "v0.100.1",
		"github.com/GoCodeAlone/workflow-plugin-authz":                    "v0.6.0",
		"github.com/moby/moby/api":                                        "v1.55.0",
		"github.com/moby/moby/client":                                     "v0.5.0",
		"github.com/ollama/ollama":                                        "v0.32.4",
		"github.com/firebase/genkit/go":                                   "v1.15.0",
		"github.com/go-jose/go-jose/v4":                                   "v4.1.6",
		"github.com/klauspost/compress":                                   "v1.21.0",
		"go.opentelemetry.io/otel":                                        "v1.48.0",
		"go.opentelemetry.io/otel/metric":                                 "v1.48.0",
		"go.opentelemetry.io/otel/sdk":                                    "v1.48.0",
		"go.opentelemetry.io/otel/trace":                                  "v1.48.0",
		"go.opentelemetry.io/otel/exporters/otlp/otlptrace":               "v1.48.0",
		"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp": "v1.48.0",
		"go.yaml.in/yaml/v4":                                              "v4.0.0",
		"golang.org/x/text":                                               "v0.44.0",
		"google.golang.org/grpc":                                          "v1.85.0",
	}

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve repository root")
	}
	path := filepath.Join(filepath.Dir(file), "go.mod")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	mod, err := modfile.Parse(path, raw, nil)
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}

	versions := make(map[string]string, len(required))
	for _, requirement := range mod.Require {
		if _, tracked := required[requirement.Mod.Path]; tracked {
			versions[requirement.Mod.Path] = requirement.Mod.Version
		}
	}
	for module, want := range required {
		if got := versions[module]; got != want {
			t.Errorf("%s version = %q, want %q", module, got, want)
		}
	}

	for _, requirement := range mod.Require {
		if requirement.Mod.Path == "github.com/docker/docker" && !requirement.Indirect {
			t.Error("github.com/docker/docker must not remain a direct requirement")
		}
	}

	for _, replacement := range mod.Replace {
		_, tracked := required[replacement.Old.Path]
		if tracked || replacement.Old.Path == "github.com/docker/docker" {
			t.Errorf("%s must not have a replace directive", replacement.Old.Path)
		}
	}
}
