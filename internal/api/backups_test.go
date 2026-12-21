package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/store/db"
)

// The API names the databases a dump left out, and leaves the field off when
// there were none.
func TestBackupDTODatabasesLeftOut(t *testing.T) {
	for stored, want := range map[string]string{
		"analytics\nodd name": `"databases_left_out":["analytics","odd name"]`,
		"":                    "",
	} {
		body, err := json.Marshal(toBackupDTO(db.Backup{DatabasesLeftOut: stored}))
		if err != nil {
			t.Fatal(err)
		}
		if has := strings.Contains(string(body), "databases_left_out"); has != (want != "") || !strings.Contains(string(body), want) {
			t.Errorf("stored %q gives %s, want %q", stored, body, want)
		}
	}
}
