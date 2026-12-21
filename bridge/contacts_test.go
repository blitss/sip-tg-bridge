package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestContacts(t *testing.T) {
	dir := t.TempDir()
	vcf := filepath.Join(dir, "c.vcf")
	os.WriteFile(vcf, []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nN:;Ann;;;\r\nFN:Ann\r\nTEL;type=CELL;waid=79990001122:+7 999 000-11-22\r\nitem1.TEL:8 (812) 111-22-33\r\nEND:VCARD\r\n"), 0o600)
	js := filepath.Join(dir, "c.json")
	c := LoadContacts(vcf, js)
	for _, n := range []string{"79990001122", "+79990001122", "89990001122", "78121112233"} {
		if c.Name(n) != "Ann" {
			t.Fatal(n, c.Name(n))
		}
	}
	if c.Label("70000000000") != "70000000000" {
		t.Fatal("unknown number labelled")
	}
	got, err := c.Remember("12-21 08:13Z incoming 79173087614 [default] missed", " Bob ")
	if err != nil || got != "79173087614" {
		t.Fatal(got, err)
	}
	if LoadContacts(vcf, js).Name("+7 917 308-76-14") != "Bob" {
		t.Fatal("saved name not persisted")
	}
	if n, _ := c.Remember("no number here", "X"); n != "" {
		t.Fatal("remembered without a number")
	}
}
