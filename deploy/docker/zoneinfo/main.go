package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
)

func main() {
	if err := pack(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func pack(in io.Reader, out io.Writer) error {
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	zones, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	w, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		return err
	}
	for _, zone := range zones.File {
		raw, err := fs.ReadFile(zones, zone.Name)
		if err != nil {
			return err
		}
		if len(zone.Name) > 255 || len(raw) > 65535 {
			return fmt.Errorf("time zone record too large: %s", zone.Name)
		}
		// Name length, TZif length, name, TZif bytes.
		header := binary.BigEndian.AppendUint16([]byte{byte(len(zone.Name))}, uint16(len(raw)))
		if _, err := w.Write(append(header, zone.Name...)); err != nil {
			return err
		}
		if _, err := w.Write(raw); err != nil {
			return err
		}
	}
	return w.Close()
}
