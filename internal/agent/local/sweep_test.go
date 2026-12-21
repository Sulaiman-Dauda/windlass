package local

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// RemoveHelpers takes only labelled containers made before the cutoff, in
// any state, and takes anonymous volumes along with a scratch database only.
func TestRemoveHelpers(t *testing.T) {
	cutoff := time.Now().Add(-6 * time.Hour)
	old, young := cutoff.Add(-time.Minute).Unix(), cutoff.Add(time.Minute).Unix()
	var removed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.47")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if r.URL.Query().Get("all") != "1" || !strings.Contains(r.URL.Query().Get("filters"), "windlass.helper") {
				t.Errorf("list = %s", r.URL.RawQuery)
			}
			row := func(id, label, state string, created int64) string {
				return fmt.Sprintf(`{"Id":%q,"Names":["/%s"],"State":%q,"Created":%d,"Labels":{%s}}`, id, id, state, created, label)
			}
			fmt.Fprintf(w, "[%s]", strings.Join([]string{
				row("verify-old", `"windlass.helper":"verify"`, "running", old),
				row("verify-young", `"windlass.helper":"verify"`, "running", young),
				row("files-old", `"windlass.helper":"files"`, "created", old),
				row("stuck-old", `"windlass.helper":"files"`, "created", old),
				row("copy-old", `"windlass.helper":"copy-volume"`, "exited", old),
				// A daemon or proxy that ignores the filter must not cost anyone a container.
				row("shop-db-1", `"com.docker.compose.project":"shop"`, "running", old),
			}, ","))
		case r.Method == http.MethodDelete:
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if id == "stuck-old" {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"device busy"}`)
				return
			}
			removed = append(removed, fmt.Sprintf("%s force=%s v=%s", id, r.URL.Query().Get("force"), r.URL.Query().Get("v")))
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	l, err := New(Config{ProjectsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	names, err := l.Docker().RemoveHelpers(context.Background(), cutoff)
	if err == nil || !strings.Contains(err.Error(), "stuck-old") {
		t.Errorf("err = %v, want the one that would not go named", err)
	}
	if want := []string{"verify-old", "files-old", "copy-old"}; !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if want := []string{"verify-old force=1 v=1", "files-old force=1 v=", "copy-old force=1 v="}; !slices.Equal(removed, want) {
		t.Errorf("removed = %v, want %v", removed, want)
	}
}
