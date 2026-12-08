// Command zip packs a folder into a zip, marking the mac launcher and binaries executable (0755).
// Usage: go run ./tools/zip <out.zip> <dir>
package main

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: zip <out.zip> <dir>")
		os.Exit(2)
	}
	if err := pack(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func pack(out, dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, n := range names {
		src, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			return err
		}
		st, _ := src.Stat()
		h, err := zip.FileInfoHeader(st)
		if err != nil {
			src.Close()
			return err
		}
		h.Name = n
		h.Method = zip.Deflate
		mode := os.FileMode(0o644)
		if strings.HasSuffix(n, ".command") || strings.Contains(n, "-mac-") {
			mode = 0o755
		}
		h.SetMode(mode)              // sets unix mode bits in external attrs
		h.CreatorVersion = 3<<8 | 20 // unix
		w, err := zw.CreateHeader(h)
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(w, src)
		src.Close()
		if err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return f.Close()
}
