package db_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

// riverVersions are River's schema versions that the goose migrations hold,
// one file each: River commits between them (version 4 adds an enum value
// that a later one uses). Version 1 is River's own migration table, which
// goose replaces.
const riverFirst, riverLast, riverFile = 2, 8, "migrations/%05d_river_%03d.sql"

// The goose files are River's own migration SQL for the version of the
// module in go.mod. After an upgrade of River that changes its schema this
// fails: add a file for the new version and raise riverLast.
// CBS_UPDATE_RIVER=1 writes the files.
func TestRiverSchema(t *testing.T) {
	migrator, err := rivermigrate.New(riverpgxv5.New(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	all := migrator.AllVersions()
	if got := all[len(all)-1].Version; got != riverLast {
		t.Fatalf("River's schema is at version %d, the goose migrations at %d", got, riverLast)
	}
	for v := riverFirst; v <= riverLast; v++ {
		m, err := migrator.GetVersion(v)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("-- +goose Up\n\n-- River's schema, version %d: its own migration SQL, unchanged.\n-- Checked by TestRiverSchema.\n-- +goose StatementBegin\n%s\n-- +goose StatementEnd\n",
			v, strings.TrimSpace(strings.ReplaceAll(m.SQLUp, "/* TEMPLATE: schema */", "")))
		name := fmt.Sprintf(riverFile, v-1, v)
		if os.Getenv("CBS_UPDATE_RIVER") != "" {
			if err := os.WriteFile(name, []byte(want), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(name); err != nil || string(got) != want {
			t.Errorf("%s is not River's migration SQL of version %d (%v)", name, v, err)
		}
	}
}
