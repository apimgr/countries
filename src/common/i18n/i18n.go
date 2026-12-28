// Package i18n provides the embedded translations shared by application binaries.
package i18n

import (
	"context"
	"embed"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/currency"
	"golang.org/x/text/feature/plural"
	xlanguage "golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

//go:embed locales/*.json
var localeFiles embed.FS

type locale struct {
	Meta struct {
		Language   string `json:"language"`
		Name       string `json:"name"`
		NativeName string `json:"native_name"`
		Direction  string `json:"direction"`
	} `json:"meta"`
	Values  map[string]string            `json:"-"`
	Plurals map[string]map[string]string `json:"plurals"`
}

type language struct {
	Code             string
	Name             string
	NativeName       string
	Direction        string
	PluralCategories []string
}

var languageRegistry = []language{
	{Code: "en", Name: "English", NativeName: "English", Direction: "ltr", PluralCategories: []string{"one", "other"}},
	{Code: "es", Name: "Spanish", NativeName: "Español", Direction: "ltr", PluralCategories: []string{"one", "other"}},
	{Code: "fr", Name: "French", NativeName: "Français", Direction: "ltr", PluralCategories: []string{"one", "other"}},
	{Code: "ar", Name: "Arabic", NativeName: "العربية", Direction: "rtl", PluralCategories: []string{"zero", "one", "two", "few", "many", "other"}},
	{Code: "de", Name: "German", NativeName: "Deutsch", Direction: "ltr", PluralCategories: []string{"one", "other"}},
	{Code: "it", Name: "Italian", NativeName: "Italiano", Direction: "ltr", PluralCategories: []string{"one", "many", "other"}},
	{Code: "zh", Name: "Chinese", NativeName: "中文", Direction: "ltr", PluralCategories: []string{"other"}},
	{Code: "ja", Name: "Japanese", NativeName: "日本語", Direction: "ltr", PluralCategories: []string{"other"}},
}

func registeredLanguage(code string) (language, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	for _, item := range languageRegistry {
		if item.Code == code {
			return item, true
		}
	}
	return language{}, false
}

var (
	loadOnce sync.Once
	locales  map[string]locale
)

func load() {
	locales = make(map[string]locale)
	entries, _ := localeFiles.ReadDir("locales")
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := localeFiles.ReadFile("locales/" + entry.Name())
		if err != nil {
			continue
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		var item locale
		_ = json.Unmarshal(raw["meta"], &item.Meta)
		_ = json.Unmarshal(raw["plurals"], &item.Plurals)
		item.Values = make(map[string]string)
		for key, value := range raw {
			if key == "meta" || key == "plurals" {
				continue
			}
			flattenMessages(item.Values, key, value)
		}
		locales[item.Meta.Language] = item
	}
}

func flattenMessages(values map[string]string, prefix string, raw json.RawMessage) {
	var message string
	if json.Unmarshal(raw, &message) == nil {
		values[prefix] = message
		return
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(raw, &nested) != nil {
		return
	}
	for key, value := range nested {
		flattenMessages(values, prefix+"."+key, value)
	}
}

func getLocales() map[string]locale {
	loadOnce.Do(load)
	return locales
}

// IsSupported reports whether the language has an embedded translation catalog.
func IsSupported(lang string) bool {
	_, ok := registeredLanguage(lang)
	return ok
}

// Translate returns a translated string, falling back to English and then the key.
func Translate(lang, key string) string {
	catalogs := getLocales()
	lang = strings.ToLower(strings.TrimSpace(lang))
	if value := catalogs[lang].Values[key]; value != "" {
		return value
	}
	if value := catalogs["en"].Values[key]; value != "" {
		return value
	}
	return key
}

// TranslateFormat substitutes named placeholders literally in a translated message.
func TranslateFormat(lang, key string, args map[string]string) string {
	message := Translate(lang, key)
	for name, value := range args {
		message = strings.ReplaceAll(message, "{"+name+"}", value)
	}
	return message
}

// FormatNumber formats a decimal number with the locale's grouping and decimal separators.
func FormatNumber(value float64, lang string) string {
	return localizedPrinter(lang).Sprint(number.Decimal(value))
}

// FormatPercent formats a ratio as a locale-aware percentage.
func FormatPercent(value float64, lang string) string {
	return FormatNumber(value*100, lang) + localizedPrinter(lang).Sprint("%")
}

// FormatCurrency formats an amount using a recognized ISO 4217 currency code.
func FormatCurrency(value float64, code, lang string) string {
	unit, err := currency.ParseISO(strings.ToUpper(strings.TrimSpace(code)))
	if err != nil {
		return strings.TrimSpace(code) + " " + FormatNumber(value, lang)
	}
	formatted := localizedPrinter(lang).Sprint(currency.Symbol.Default(unit)(value))
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(lang)), "en") {
		formatted = strings.Replace(formatted, " ", "", 1)
	}
	return formatted
}

func localizedPrinter(lang string) *message.Printer {
	if _, ok := registeredLanguage(strings.ToLower(strings.TrimSpace(lang))); !ok {
		lang = "en"
	}
	tag, err := xlanguage.Parse(lang)
	if err != nil {
		tag = xlanguage.English
	}
	return message.NewPrinter(tag)
}

type timeZoneContextKey struct{}

// WithTimeZone stores the request's already-resolved location in its context.
func WithTimeZone(r *http.Request, zone *time.Location) *http.Request {
	if r == nil || zone == nil {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), timeZoneContextKey{}, zone))
}

// RequestTimeZone returns the location resolved for a request, or the configured default.
func RequestTimeZone(r *http.Request) *time.Location {
	if r != nil {
		if zone, ok := r.Context().Value(timeZoneContextKey{}).(*time.Location); ok && zone != nil {
			return zone
		}
	}
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.UTC
	}
	return zone
}

// FormatTime formats a timestamp using the request's pre-resolved locale and timezone.
func FormatTime(r *http.Request, value time.Time, lang string) string {
	return FormatTimeInZone(value, lang, RequestTimeZone(r))
}

// FormatTimeInZone formats using the locale's date-time layout and an explicit location.
func FormatTimeInZone(value time.Time, lang string, zone *time.Location) string {
	return formatDateTimeInZone(value, lang, zone, "format.datetime", "01/02/2006 3:04 PM")
}

// FormatDateInZone formats a date using the locale's Go reference-time layout.
func FormatDateInZone(value time.Time, lang string, zone *time.Location) string {
	return formatDateTimeInZone(value, lang, zone, "format.date", "01/02/2006")
}

// FormatClockInZone formats a time of day using the locale's Go reference-time layout.
func FormatClockInZone(value time.Time, lang string, zone *time.Location) string {
	return formatDateTimeInZone(value, lang, zone, "format.time", "3:04 PM")
}

func formatDateTimeInZone(value time.Time, lang string, zone *time.Location, key, fallback string) string {
	if _, ok := registeredLanguage(lang); !ok {
		lang = "en"
	}
	if zone == nil {
		zone = time.UTC
	}
	layout := Translate(lang, key)
	if layout == key {
		layout = fallback
	}
	localized := value.In(zone)
	formatted := localized.Format(layout)
	if am, pm := Translate(lang, "format.am"), Translate(lang, "format.pm"); am != "format.am" && pm != "format.pm" {
		formatted = strings.ReplaceAll(formatted, "AM", am)
		formatted = strings.ReplaceAll(formatted, "PM", pm)
	}
	digits := Translate(lang, "format.digits")
	if len([]rune(digits)) == 10 {
		var b strings.Builder
		for _, r := range formatted {
			if r >= '0' && r <= '9' {
				b.WriteRune([]rune(digits)[r-'0'])
			} else {
				b.WriteRune(r)
			}
		}
		formatted = b.String()
	}
	return formatted
}

// TranslatePlural selects a localized plural message using CLDR categories.
// Plural messages are stored in each locale's nested "plurals" object.
func TranslatePlural(lang, key string, count int) string {
	catalogs := getLocales()
	lang = strings.ToLower(strings.TrimSpace(lang))
	key = strings.TrimPrefix(key, "plurals.")
	if _, ok := registeredLanguage(lang); !ok {
		lang = "en"
	}
	if value := pluralMessage(catalogs[lang].Plurals[key], lang, count); value != "" {
		return value
	}
	if lang != "en" {
		if value := pluralMessage(catalogs["en"].Plurals[key], "en", count); value != "" {
			return value
		}
	}
	return key
}

func pluralMessage(forms map[string]string, lang string, count int) string {
	if len(forms) == 0 {
		return ""
	}
	category := pluralCategory(lang, count)
	if count == 0 && forms["zero"] != "" {
		category = "zero"
	}
	message := forms[category]
	if message == "" {
		message = forms["other"]
	}
	if message == "" {
		return ""
	}
	return strings.ReplaceAll(message, "{count}", strconv.Itoa(count))
}

func pluralCategory(lang string, count int) string {
	if strings.EqualFold(strings.TrimSpace(lang), "it") && count != 0 && count%1_000_000 == 0 {
		return "many"
	}
	tag, err := xlanguage.Parse(lang)
	if err != nil {
		tag = xlanguage.English
	}
	switch plural.Cardinal.MatchPlural(tag, count, 0, 0, 0, 0) {
	case plural.Zero:
		return "zero"
	case plural.One:
		return "one"
	case plural.Two:
		return "two"
	case plural.Few:
		return "few"
	case plural.Many:
		return "many"
	default:
		return "other"
	}
}

// Direction returns the writing direction configured for a language.
func Direction(lang string) string {
	if item, ok := registeredLanguage(lang); ok {
		return item.Direction
	}
	return "ltr"
}

// Languages returns supported language codes in stable order.
func Languages() []string {
	items := make([]string, 0, len(languageRegistry))
	for _, item := range languageRegistry {
		items = append(items, item.Code)
	}
	return items
}

// NativeName returns the language's self-name for the language selector.
func NativeName(lang string) string {
	if item, ok := registeredLanguage(lang); ok {
		return item.NativeName
	}
	return "English"
}

// Keys returns the sorted translation keys in the English catalog.
func Keys() []string {
	keys := make([]string, 0, len(getLocales()["en"].Values))
	for key := range getLocales()["en"].Values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
