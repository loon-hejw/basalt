package filetree

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/core/safefs"
)

const MaxManifestBytes = 12 << 20

var ErrManifestSize = errors.New("stage manifest exceeds metadata limit")

func readManifestBytes(r io.Reader) ([]byte, error) {
	b, err := safefs.ReadLimited(r, MaxManifestBytes)
	if err != nil && strings.HasPrefix(err.Error(), "data exceeds ") {
		return nil, ErrManifestSize
	}
	return b, err
}

func (m Manifest) Encode() ([]byte, error) {
	if err := m.Validate(0); err != nil {
		return nil, err
	}
	b, err := json.Marshal(m)
	if err == nil && len(b) > MaxManifestBytes {
		return nil, ErrManifestSize
	}
	return b, err
}

func ReadManifest(r io.Reader, limit int64) (Manifest, error) {
	b, err := readManifestBytes(r)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if open, err := d.Token(); err != nil || open != json.Delim('[') {
		return nil, errors.New("invalid stage manifest")
	}
	m := Manifest{}
	for d.More() {
		if len(m) >= MaxArchiveEntries {
			return nil, ErrArchiveLimit
		}
		var e ManifestEntry
		if err = d.Decode(&e); err != nil {
			return nil, err
		}
		m = append(m, e)
	}
	if _, err = d.Token(); err != nil {
		return nil, err
	}
	if _, err = d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid trailing manifest data")
	}
	return m, m.Validate(limit)
}

func WriteDelta(out io.Writer, m Manifest, include map[string]bool, open OpenBlob) error {
	b, err := m.Encode()
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	if err = tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0600, Size: int64(len(b))}); err != nil {
		return err
	}
	if _, err = tw.Write(b); err != nil {
		return err
	}
	sent := make(map[string]bool, len(include))
	for _, e := range m {
		if !include[e.Digest] || sent[e.Digest] {
			continue
		}
		sent[e.Digest] = true
		f, err := open(e)
		if err != nil {
			return err
		}
		if err = tw.WriteHeader(&tar.Header{Name: "blobs/" + e.Digest, Mode: 0600, Size: e.Size}); err == nil {
			err = copyBlob(tw, f, e)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}

func ReadDelta(r io.Reader, store BlobStore, limit int64) (Manifest, error) {
	gz, err := gzip.NewReader(limitReader(r, limit))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	body := limitReader(gz, limit)
	tr := tar.NewReader(body)
	h, err := tr.Next()
	if err != nil {
		return nil, err
	}
	if h.Name != "manifest.json" || h.Typeflag != tar.TypeReg || h.Size > MaxManifestBytes {
		return nil, errors.New("invalid stage delta header")
	}
	m, err := ReadManifest(tr, limit)
	if err != nil {
		return nil, err
	}
	files := m.Files()
	for {
		if h, err = tr.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		key, ok := strings.CutPrefix(h.Name, "blobs/")
		e, expected := files[key]
		if !ok || !expected || e.Size != h.Size || h.Typeflag != tar.TypeReg {
			return nil, errors.New("unexpected stage blob")
		}
		if err = store.Put(e, tr); err != nil {
			return nil, err
		}
		delete(files, key)
	}
	_, err = io.Copy(io.Discard, body)
	return m, err
}

func (s BlobStore) Receive(r io.Reader, limit int64) (Manifest, error) {
	if err := os.MkdirAll(string(s), 0700); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(string(s), ".upload-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	m, err := ReadDelta(r, BlobStore(tmp), limit)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return nil, err
	}
	for _, item := range entries {
		if err := os.Rename(filepath.Join(tmp, item.Name()), filepath.Join(string(s), item.Name())); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (s BlobStore) Trim(limit int64, current Manifest) error {
	items, err := os.ReadDir(string(s))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	keep := current.Files()
	var total int64
	var old []os.FileInfo
	for _, item := range items {
		if !DigestValid(item.Name()) {
			continue
		}
		info, err := item.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		total += info.Size()
		if _, ok := keep[item.Name()]; !ok {
			old = append(old, info)
		}
	}
	if total <= limit {
		return nil
	}
	slices.SortFunc(old, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for _, info := range old {
		if err := os.Remove(filepath.Join(string(s), info.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if total -= info.Size(); total <= limit {
			break
		}
	}
	return nil
}

func DecodeDigests(r io.Reader) (map[string]bool, error) {
	b, err := readManifestBytes(r)
	if err != nil {
		return nil, err
	}
	var keys []string
	if err = json.Unmarshal(b, &keys); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		if !DigestValid(key) {
			return nil, errors.New("invalid stage digest")
		}
		out[key] = true
	}
	return out, nil
}

func (s BlobStore) Remember(m Manifest, root *os.Root) error {
	for _, e := range m.Files() {
		if has, err := s.Has(e); err != nil || has {
			if err != nil {
				return err
			}
			continue
		}
		f, err := root.Open(e.Path)
		if err != nil {
			return err
		}
		if err = errors.Join(s.Put(e, f), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func MarshalDigests(keys []string) (io.Reader, error) {
	b, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxManifestBytes {
		return nil, ErrManifestSize
	}
	return bytes.NewReader(b), nil
}
