//go:build lite && compacttz

package config

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPackedLocations(t *testing.T) {
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	input, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(root)), "lib/time/zoneinfo.zip"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := zip.NewReader(bytes.NewReader(input), int64(len(input)))
	if err != nil {
		t.Fatal(err)
	}
	zones, err := unpackZones()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range source.File {
		raw, err := fs.ReadFile(source, entry.Name)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := zones[entry.Name]
		if !ok || !bytes.Equal(got, raw) {
			t.Fatalf("zone %s differs from the source archive", entry.Name)
		}
		if _, err := time.LoadLocationFromTZData(entry.Name, got); err != nil {
			t.Fatalf("%s: %v", entry.Name, err)
		}
	}
	if _, ok := zones["Invalid/Location"]; ok {
		t.Fatal("accepted invalid location")
	}
	for _, input := range [][]byte{{1}, {1, 0, 1}} {
		if _, err := indexZones(input); err == nil {
			t.Fatal("accepted truncated zone archive")
		}
	}
}
