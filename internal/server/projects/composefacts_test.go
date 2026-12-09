package projects

import (
	"slices"
	"testing"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// Cached compose facts follow every input: the same compose reads differently
// when a shared variable it uses changes, and a caller changing its copy
// does not change the next answer.
func TestComposeFactsFollowInputs(t *testing.T) {
	cfg := &nagiv1.ContainerConfig{Compose: "services:\n  app:\n    image: ${IMG}\n    network_mode: ${NET:-bridge}\n    volumes: [\"db:/data\"]\nvolumes:\n  db:\n    external: ${EXT:-false}\n"}
	env := func(kv ...string) []*nagiv1.EnvVar {
		var out []*nagiv1.EnvVar
		for i := 0; i < len(kv); i += 2 {
			out = append(out, &nagiv1.EnvVar{Key: kv[i], Value: kv[i+1]})
		}
		return out
	}
	read := func(shared []*nagiv1.EnvVar) composeFacts {
		return loadFacts(cfg, "web", shared, "/srv/p/web/data", "nagi-p-web", "/srv/p/web/data")
	}
	for range 2 { // the second round is served from the cache
		a := read(env("IMG", "nginx:1"))
		b := read(env("IMG", "nginx:2", "NET", "host", "EXT", "true"))
		if !a.ok || a.images["app"] != "nginx:1" || len(a.hostNet) != 0 || !a.stateful || len(a.unmanaged) != 0 {
			t.Fatalf("a: %+v", a)
		}
		if !b.ok || b.images["app"] != "nginx:2" || !slices.Equal(b.hostNet, []string{"app"}) || b.stateful || !slices.Equal(b.unmanaged, []string{"db"}) {
			t.Fatalf("b: %+v", b)
		}
		b.unmanaged[0], b.images["app"] = "changed", "changed"
	}
	if f := loadFacts(&nagiv1.ContainerConfig{Compose: "services: ["}, "web", nil, "/d", "p", "/d"); f.ok {
		t.Fatal("broken compose read as ok")
	}
}
