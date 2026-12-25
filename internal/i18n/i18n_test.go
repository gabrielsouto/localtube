package i18n

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// messages finds every translatable message in the templates and the Go code.
func messages(t *testing.T) []string {
	t.Helper()
	var keys []string
	seen := map[string]bool{}
	add := func(quoted string) {
		s, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatalf("unquote %s: %v", quoted, err)
		}
		if !seen[s] {
			seen[s] = true
			keys = append(keys, s)
		}
	}
	str := `("(?:[^"\\]|\\.)*"|` + "`[^`]*`" + `)`
	tmplRe := []*regexp.Regexp{
		regexp.MustCompile(`\{\{-?\s*(?:t|th)\s+` + str),
		regexp.MustCompile(`\(t\s+` + str),
		regexp.MustCompile(`"(?:Title|Body)"\s+` + str),
	}
	goRe := []*regexp.Regexp{
		regexp.MustCompile(`\bl\.T\(\s*` + str),
		regexp.MustCompile(`Plural\([^,]+,\s*` + str + `,\s*` + str),
		regexp.MustCompile(`\{"(?:home|channels|mychannel|upload|live|shortcut|trash|accounts)",\s*` + str + `,\s*` + str + `,\s*"[a-z0-9-]+",\s*"/`),
	}
	walk := func(root, ext string, res []*regexp.Regexp) {
		filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ext) || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, _ := os.ReadFile(p)
			for _, re := range res {
				for _, m := range re.FindAllStringSubmatch(string(b), -1) {
					for _, g := range m[1:] {
						if g != "" {
							add(g)
						}
					}
				}
			}
			return nil
		})
	}
	walk("../../web/templates", ".html", tmplRe)
	walk("..", ".go", goRe)
	return keys
}

func TestPortugueseIsComplete(t *testing.T) {
	keys := messages(t)
	if len(keys) < 100 {
		t.Fatalf("found only %d messages; the extractor is broken", len(keys))
	}
	var missing []string
	for _, k := range keys {
		if _, ok := pt[k]; !ok {
			missing = append(missing, strconv.Quote(k))
		}
	}
	if len(missing) > 0 {
		t.Errorf("%d messages without Portuguese translation:\n%s", len(missing), strings.Join(missing, "\n"))
	}
	// format verbs must match
	verb := regexp.MustCompile(`%[-+# 0]*[0-9]*[sdqvf%]`)
	for en, tr := range pt {
		if strings.Join(verb.FindAllString(en, -1), " ") != strings.Join(verb.FindAllString(tr, -1), " ") {
			t.Errorf("format verbs differ: %q -> %q", en, tr)
		}
	}
}

func TestFormatting(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	cases := []struct{ got, want string }{
		{English.Ago(now.Add(-30*time.Second), now), "just now"},
		{English.Ago(now.Add(-time.Minute), now), "1 minute ago"},
		{English.Ago(now.Add(-5*time.Hour), now), "5 hours ago"},
		{English.Ago(now.Add(-30*time.Hour), now), "yesterday"},
		{English.Ago(now.Add(-8*24*time.Hour), now), "1 week ago"},
		{Portuguese.Ago(now.Add(-61*24*time.Hour), now), "há 2 meses"},
		{Portuguese.Ago(now.Add(-800*24*time.Hour), now), "há 2 anos"},
		{English.Date(now, false), "Nov 28, 2026"},
		{English.Date(now, true), "Nov 28, 2026 at 12:00"},
		{Portuguese.Date(now, true), "28 de nov. de 2026 às 12:00"},
		{English.Views(0), "No views"},
		{English.Views(1234), "1.2K views"},
		{Portuguese.Views(1234), "1,2 mil visualizações"},
		{Portuguese.Views(15000), "15 mil visualizações"},
		{English.Bytes(10462195), "10 MB"},
		{Portuguese.Bytes(53_250_000_000), "49,6 GB"},
		{English.Bytes(1023), "1,023 B"},
		{English.AutoTitle(now), "Video from Nov 28, 2026, 12:00"},
		{Portuguese.AutoTitle(now), "Vídeo de 28 de nov. de 2026, 12:00"},
		{Duration(3725), "1:02:05"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

func TestLanguageChoice(t *testing.T) {
	if l := FromAcceptLanguage("pt-BR,pt;q=0.9,en;q=0.8", English); l != Portuguese {
		t.Errorf("pt-BR header gave %s", l.Code)
	}
	if l := FromAcceptLanguage("de-DE,en;q=0.5", Portuguese); l != English {
		t.Errorf("de/en header gave %s", l.Code)
	}
	if l := FromAcceptLanguage("", English); l != English {
		t.Errorf("empty header gave %s", l.Code)
	}
	if l, ok := Get("pt"); !ok || l != Portuguese {
		t.Errorf("Get(pt) failed")
	}
}
