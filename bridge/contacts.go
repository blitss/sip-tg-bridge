package bridge

import (
	"bufio"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync"
)

// Contacts maps phone numbers to names: a vCard export (read-only) plus names the owner
// assigns by replying to a call notice, which persist in a JSON file and win over the vCard.
type Contacts struct {
	mu    sync.Mutex
	names map[string]string
	saved map[string]string
	path  string
}

var phonePattern = regexp.MustCompile(`\+?\d[\d\s()-]{8,}\d`)

// phoneKey reduces a number to its last 10 digits, so +7 999…, 8 999… and 999… match.
// ponytail: last-10 keying can merge two foreign numbers that differ only in country code.
func phoneKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) < 7 {
		return ""
	}
	return d[max(0, len(d)-10):]
}

// LoadContacts reads vcfPath (missing is fine) and the saved names at jsonPath.
func LoadContacts(vcfPath, jsonPath string) *Contacts {
	c := &Contacts{names: map[string]string{}, saved: map[string]string{}, path: jsonPath}
	if f, err := os.Open(vcfPath); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var name string
		var tels []string
		for sc.Scan() {
			line := strings.TrimRight(sc.Text(), "\r")
			key, val, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			field := strings.ToUpper(strings.SplitN(key, ";", 2)[0])
			switch {
			case field == "BEGIN":
				name, tels = "", nil
			case field == "FN":
				name = strings.TrimSpace(strings.ReplaceAll(val, `\,`, ","))
			case strings.HasSuffix(field, "TEL"):
				tels = append(tels, val)
			case field == "END" && name != "":
				for _, t := range tels {
					if k := phoneKey(t); k != "" {
						if _, dup := c.names[k]; !dup {
							c.names[k] = name
						}
					}
				}
			}
		}
	}
	if b, err := os.ReadFile(jsonPath); err == nil {
		_ = json.Unmarshal(b, &c.saved)
	}
	return c
}

func (c *Contacts) Name(number string) string {
	if c == nil {
		return ""
	}
	k := phoneKey(number)
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.saved[k]; n != "" {
		return n
	}
	return c.names[k]
}

// Label is "number (name)", or the number alone if it is unknown.
func (c *Contacts) Label(number string) string {
	if n := c.Name(number); n != "" {
		return number + " (" + n + ")"
	}
	return number
}

// Remember saves name for the first phone number found in text and returns that number.
func (c *Contacts) Remember(text, name string) (string, error) {
	number := phonePattern.FindString(text)
	name = strings.TrimSpace(name)
	k := phoneKey(number)
	if k == "" || name == "" {
		return "", nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saved[k] = name
	b, _ := json.MarshalIndent(c.saved, "", " ")
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", err
	}
	return number, os.Rename(tmp, c.path)
}
