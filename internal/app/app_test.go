package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseFlags(t *testing.T) {
	f := DefaultFlags()
	rest, err := ParseFlags([]string{"--yes", "--max-cost=$2.5", "--class", "archive", "--objects", "70k", "--bytes", "56GB", "--local-bytes", "1.5GiB", "cp", "-r", "a", "gs://b"}, &f)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Yes || f.MaxCost != 2.5 || f.Ov.Class != "archive" || f.Ov.Objects != 70000 || f.Ov.Bytes != 56e9 || f.Ov.LocalBytes != 1.5*(1<<30) {
		t.Errorf("%+v", f)
	}
	if len(rest) != 4 || rest[0] != "cp" {
		t.Errorf("rest %v", rest)
	}
	if _, err := ParseFlags([]string{"--objects", "lots"}, &f); err == nil {
		t.Error("bad number accepted")
	}
	t.Setenv("GCOST_MAX", "0.5")
	if DefaultFlags().MaxCost != 0.5 {
		t.Error("GCOST_MAX")
	}
}

func TestLoadPricesPrefersNewerUserCopy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	p, src, err := LoadPrices()
	if err != nil || src != "embedded" || len(p.File.SKUs) < 100 {
		t.Fatal(src, err)
	}
	path := UserPricesPath()
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"fetched":"2099-01-01T00:00:00Z","skus":[{"id":"X"}]}`), 0o644)
	_, src, _ = LoadPrices()
	if src != path {
		t.Errorf("newer user copy not used: %s", src)
	}
	os.WriteFile(path, []byte(`not json`), 0o644)
	if _, src, _ = LoadPrices(); src != "embedded" {
		t.Error("a broken user copy must fall back to the embedded prices")
	}
}
