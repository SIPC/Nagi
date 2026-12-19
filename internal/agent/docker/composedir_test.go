package docker

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestHostDirs(t *testing.T) {
	for _, warnings := range []bool{false, true} {
		d := historyClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/containers/json"):
				if r.URL.Query().Get("all") == "" {
					t.Error("stopped containers excluded")
				}
				io.WriteString(w, `[{"Labels":{"com.docker.compose.project.working_dir":"/compose"},"Mounts":[{"Source":"/bind"}]}]`)
			case strings.HasSuffix(r.URL.Path, "/volumes"):
				if warnings {
					io.WriteString(w, `{"Warnings":["incomplete"]}`)
					return
				}
				io.WriteString(w, `{"Volumes":[{"Options":{"device":"/volume"}}]}`)
			default:
				t.Errorf("unexpected path: %s", r.URL.Path)
			}
		})
		dirs, err := d.HostDirs(t.Context())
		if warnings != (err != nil) || !warnings && !slices.Equal(dirs, []string{"/compose", "/bind", "/volume"}) {
			t.Fatalf("warnings=%v dirs=%v err=%v", warnings, dirs, err)
		}
	}
}
