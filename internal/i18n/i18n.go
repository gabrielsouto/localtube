// Package i18n holds the UI translations and locale-aware formatting.
//
// Messages are written in English in the code and templates; other languages map the English
// text to their own (gettext style). A missing translation falls back to English.
package i18n

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Lang is one UI language.
type Lang struct {
	Code   string // BCP 47, e.g. "en", "pt-BR"
	Name   string // name of the language in itself
	msgs   map[string]string
	months []string // short month names
	// decimal and thousands separators
	dec, thou string
}

// T translates msg and, with args, formats it like fmt.Sprintf.
func (l *Lang) T(msg string, args ...any) string {
	if l != nil && l.msgs != nil {
		if tr, ok := l.msgs[msg]; ok && tr != "" {
			msg = tr
		}
	}
	if len(args) > 0 {
		return fmt.Sprintf(msg, args...)
	}
	return msg
}

// Plural picks one or many by n and formats with n as the first argument.
func (l *Lang) Plural(n int, one, many string) string {
	if n == 1 {
		return l.T(one, n)
	}
	return l.T(many, n)
}

var (
	// English is the default language.
	English = &Lang{Code: "en", Name: "English",
		months: []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"},
		dec:    ".", thou: ","}
	// Portuguese is Brazilian Portuguese.
	Portuguese = &Lang{Code: "pt-BR", Name: "Português", msgs: pt,
		months: []string{"jan.", "fev.", "mar.", "abr.", "mai.", "jun.", "jul.", "ago.", "set.", "out.", "nov.", "dez."},
		dec:    ",", thou: "."}

	all = []*Lang{English, Portuguese}
)

// All lists the available languages.
func All() []*Lang { return all }

// Get finds a language by code ("pt", "pt-BR", "en-US"...). ok is false if there is none.
func Get(code string) (*Lang, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return nil, false
	}
	for _, l := range all {
		if strings.ToLower(l.Code) == code {
			return l, true
		}
	}
	base, _, _ := strings.Cut(code, "-")
	for _, l := range all {
		lb, _, _ := strings.Cut(strings.ToLower(l.Code), "-")
		if lb == base {
			return l, true
		}
	}
	return nil, false
}

// FromAcceptLanguage picks the best language for an Accept-Language header.
func FromAcceptLanguage(header string, fallback *Lang) *Lang {
	best, bestQ := fallback, -1.0
	for _, part := range strings.Split(header, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		q := 1.0
		if v, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				q = f
			}
		}
		if l, ok := Get(tag); ok && q > bestQ {
			best, bestQ = l, q
		}
	}
	return best
}

// Date formats a date: "Nov 20, 2026" / "20 de nov. de 2026" (withTime adds the time).
func (l *Lang) Date(t time.Time, withTime bool) string {
	if t.IsZero() {
		return ""
	}
	var s string
	if l.Code == "en" {
		s = fmt.Sprintf("%s %d, %d", l.months[t.Month()-1], t.Day(), t.Year())
	} else {
		s = fmt.Sprintf("%d de %s de %d", t.Day(), l.months[t.Month()-1], t.Year())
	}
	if withTime {
		s = l.T("%s at %s", s, t.Format("15:04"))
	}
	return s
}

// Ago formats how long ago t was: "3 days ago", "yesterday", "just now"...
func (l *Lang) Ago(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	diff := int(now.Sub(t).Seconds())
	if diff < 0 {
		return l.T("now")
	}
	minutes, hours, days := diff/60, diff/3600, diff/86400
	switch {
	case diff < 60:
		return l.T("just now")
	case minutes < 60:
		return l.Plural(minutes, "%d minute ago", "%d minutes ago")
	case hours < 24:
		return l.Plural(hours, "%d hour ago", "%d hours ago")
	case days == 1:
		return l.T("yesterday")
	case days < 7:
		return l.T("%d days ago", days)
	case days < 30:
		return l.Plural(days/7, "%d week ago", "%d weeks ago")
	case days < 365:
		return l.Plural(max(1, days/30), "%d month ago", "%d months ago")
	default:
		return l.Plural(days/365, "%d year ago", "%d years ago")
	}
}

// Views formats a view count: "No views", "1 view", "1.2K views".
func (l *Lang) Views(n int) string {
	switch {
	case n == 0:
		return l.T("No views")
	case n == 1:
		return l.T("1 view")
	case n >= 1000:
		dec := 1
		if n >= 10000 {
			dec = 0
		}
		s := strconv.FormatFloat(float64(n)/1000, 'f', dec, 64)
		s = strings.TrimSuffix(s, ".0")
		return l.T("%sK views", strings.Replace(s, ".", l.dec, 1))
	default:
		return l.T("%d views", n)
	}
}

// Bytes formats a size: "1.5 GB" (decimals from GB up).
func (l *Lang) Bytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	dec := 0
	if i >= 3 {
		dec = 1
	}
	return l.Number(v, dec) + " " + units[i]
}

// Number formats a number with the language's separators.
func (l *Lang) Number(v float64, decimals int) string {
	s := strconv.FormatFloat(v, 'f', decimals, 64)
	intPart, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteString(l.thou)
		}
		b.WriteRune(c)
	}
	if frac != "" {
		b.WriteString(l.dec + frac)
	}
	return b.String()
}

// Duration formats seconds as 1:05 or 1:02:03.
func Duration(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	total := int(math.Round(seconds))
	h, m, s := total/3600, total%3600/60, total%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// AutoTitle is the title of a video that was never renamed: its recording date.
func (l *Lang) AutoTitle(t time.Time) string {
	if l.Code == "en" {
		return fmt.Sprintf("Video from %s %d, %d, %s", l.months[t.Month()-1], t.Day(), t.Year(), t.Format("15:04"))
	}
	return l.T("Video from %s", fmt.Sprintf("%d de %s de %d, %s", t.Day(), l.months[t.Month()-1], t.Year(), t.Format("15:04")))
}
