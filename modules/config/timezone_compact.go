//go:build lite && compacttz

package config

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"time"
)

//go:embed zoneinfo.gz
var packedZones []byte

var locationCache sync.Map

var unpackZones = sync.OnceValues(func() (map[string][]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(packedZones))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if err := reader.Close(); err != nil {
		return nil, err
	}
	return indexZones(data)
})

func LoadLocation(name string) (*time.Location, error) {
	if name == "" || name == "UTC" {
		return time.UTC, nil
	}
	if name == "Local" {
		return time.Local, nil
	}
	if cached, ok := locationCache.Load(name); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err == nil {
		locationCache.Store(name, loc)
		return loc, nil
	}
	zones, err := unpackZones()
	if err != nil {
		return nil, err
	}
	raw, ok := zones[name]
	if !ok {
		return nil, fmt.Errorf("unknown time zone %s", name)
	}
	loc, err = time.LoadLocationFromTZData(name, raw)
	if err != nil {
		return nil, err
	}
	locationCache.Store(name, loc)
	return loc, nil
}

func indexZones(data []byte) (map[string][]byte, error) {
	zones := make(map[string][]byte, 600)
	for len(data) > 0 {
		if len(data) < 3 {
			return nil, fmt.Errorf("truncated time zone header")
		}
		start := 3 + int(data[0])
		end := start + int(binary.BigEndian.Uint16(data[1:3]))
		if end > len(data) {
			return nil, fmt.Errorf("truncated time zone data")
		}
		zones[string(data[3:start])] = data[start:end]
		data = data[end:]
	}
	return zones, nil
}
