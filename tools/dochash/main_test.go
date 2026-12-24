package main

import "testing"

func TestTextIgnoresChromeAndNoise(t *testing.T) {
	a := `<html><nav>menu</nav><main><h1>Pricing</h1><p>Archive  $0.05</p><p>Last updated 2026-12-24 UTC.</p></main><script>x()</script></html>`
	b := `<html><nav>other menu</nav><main><h1>Pricing</h1>
<p>Archive $0.05</p><p>Last updated 2027-01-02 UTC.</p></main></html>`
	if Text(a) != "Pricing Archive $0.05" || Hash(a) != Hash(b) {
		t.Errorf("%q vs %q", Text(a), Text(b))
	}
	c := `<main><p>Archive $0.06</p></main>`
	if Hash(a) == Hash(c) {
		t.Error("a price change must change the hash")
	}
}
