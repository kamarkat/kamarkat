package analytics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ReadTree reads a source directory into artefact paths: analytics.json (when
// present), dbt/, cube/ and app/. Anything else is not part of the artefact.
func ReadTree(dir string) (map[string][]byte, error) {
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if base := d.Name(); base == "target" || base == "logs" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if !inLayout(rel) {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file: links are not packed", rel)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[rel] = b
		return nil
	})
	return files, err
}

// ComputeManifest builds analytics.json for the files: the dbt project digest
// and one model per cube/ file, its id taken from the file's base name. A
// builder may write its own instead; Admit checks whichever is packed.
func ComputeManifest(files map[string][]byte) ([]byte, error) {
	m := ArtefactManifest{SchemaVersion: 1}
	m.DBTProject.Digest = DBTProjectDigest(files)
	var cubes []string
	for p := range files {
		if strings.HasPrefix(p, CubeDir) {
			cubes = append(cubes, p)
		}
	}
	sort.Strings(cubes)
	for _, p := range cubes {
		id := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(p), ".yaml"), ".yml")
		m.Models = append(m.Models, ModelEntry{ID: id, File: p, Digest: sha(files[p])})
	}
	return json.MarshalIndent(m, "", "  ")
}

// The tar rules PackLayer applies, published in the consumer contract so an
// independent builder reproduces the same bytes (ADR-123 §4).
const (
	tarBlock      = 512
	tarFileMode   = "0000644\x00"
	tarZeroID     = "0000000\x00"
	tarZeroMtime  = "00000000000\x00"
	tarTypeReg    = '0'
	tarMagic      = "ustar\x00"
	tarVersion    = "00"
	tarZeroDevice = "0000000\x00"
)

// ustarHeader is one entry's 512-byte USTAR header: the path in the name field
// (at most 100 bytes, no prefix), mode 0644, uid and gid 0, mtime 0, empty user
// and group names, device numbers 0, checksum over the header with its own field
// as eight spaces, written as six octal digits, NUL and space.
func ustarHeader(name string, size int) ([]byte, error) {
	if len(name) == 0 || len(name) > MaxPathBytes {
		return nil, fmt.Errorf("path %q must be 1 to %d bytes", name, MaxPathBytes)
	}
	h := make([]byte, tarBlock)
	put := func(off int, v string) { copy(h[off:], v) }
	put(0, name)
	put(100, tarFileMode)
	put(108, tarZeroID)
	put(116, tarZeroID)
	put(124, fmt.Sprintf("%011o\x00", size))
	put(136, tarZeroMtime)
	put(148, "        ")
	h[156] = tarTypeReg
	put(257, tarMagic)
	put(263, tarVersion)
	put(329, tarZeroDevice)
	put(337, tarZeroDevice)
	sum := 0
	for _, c := range h {
		sum += int(c)
	}
	put(148, fmt.Sprintf("%06o\x00 ", sum))
	return h, nil
}

// PackLayer is the deterministic, uncompressed artefact layer:
//   - regular files only, no directory entries, sorted by path (bytewise);
//   - each a ustarHeader, then its content padded with NULs to 512 bytes;
//   - then exactly two 512-byte zero blocks, and nothing after.
//
// Identical files always give identical bytes, from any implementation.
func PackLayer(files map[string][]byte) ([]byte, error) {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	for _, n := range names {
		h, err := ustarHeader(n, len(files[n]))
		if err != nil {
			return nil, err
		}
		buf.Write(h)
		buf.Write(files[n])
		if pad := len(files[n]) % tarBlock; pad != 0 {
			buf.Write(make([]byte, tarBlock-pad))
		}
	}
	buf.Write(make([]byte, 2*tarBlock))
	return buf.Bytes(), nil
}

// PackDir reads a source directory, adds analytics.json unless the directory
// has its own, admits the result and returns the deterministic layer.
func PackDir(dir string) ([]byte, error) {
	files, err := ReadTree(dir)
	if err != nil {
		return nil, err
	}
	if _, own := files[ManifestFile]; !own {
		man, err := ComputeManifest(files)
		if err != nil {
			return nil, err
		}
		files[ManifestFile] = man
	}
	if _, err := Admit(files); err != nil {
		return nil, fmt.Errorf("the artefact would be refused: %w", err)
	}
	return PackLayer(files)
}
