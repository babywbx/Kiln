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

var unpackZones = sync.OnceValues(func() ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(packedZones))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return data, reader.Close()
})

func LoadLocation(name string) (*time.Location, error) {
	loc, err := time.LoadLocation(name)
	if err == nil {
		return loc, nil
	}
	data, err := unpackZones()
	if err != nil {
		return nil, err
	}
	raw, err := zoneData(data, name)
	if err != nil {
		return nil, err
	}
	return time.LoadLocationFromTZData(name, raw)
}

func zoneData(data []byte, name string) ([]byte, error) {
	for len(data) > 0 {
		if len(data) < 3 {
			return nil, fmt.Errorf("truncated time zone header")
		}
		start := 3 + int(data[0])
		end := start + int(binary.BigEndian.Uint16(data[1:3]))
		if end > len(data) {
			return nil, fmt.Errorf("truncated time zone data")
		}
		if string(data[3:start]) == name {
			return data[start:end], nil
		}
		data = data[end:]
	}
	return nil, fmt.Errorf("unknown time zone %s", name)
}
