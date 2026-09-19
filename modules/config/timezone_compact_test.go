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
	data, err := unpackZones()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range source.File {
		raw, err := fs.ReadFile(source, entry.Name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := zoneData(data, entry.Name)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("zone %s differs from the source archive: %v", entry.Name, err)
		}
		if _, err := time.LoadLocationFromTZData(entry.Name, got); err != nil {
			t.Fatalf("%s: %v", entry.Name, err)
		}
	}
	for _, input := range [][]byte{nil, {1}, {1, 0, 1}, data} {
		if _, err := zoneData(input, "Invalid/Location"); err == nil {
			t.Fatal("accepted invalid location")
		}
	}
}
