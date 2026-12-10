package render

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

// NumberFormat is how a reader's locale writes amounts. The page passes it to
// util.js so that both format alike.
type NumberFormat struct {
	Group     string // between groups of digits
	Decimal   string
	Secondary int // size of the groups after the first three digits
}

var digitsRe = regexp.MustCompile(`\d+`)

// numberFormat picks the format for the first language in an Accept-Language
// header, or the English one.
func numberFormat(acceptLanguage string) NumberFormat {
	tag := language.English
	if tags, _, err := language.ParseAcceptLanguage(acceptLanguage); err == nil && len(tags) > 0 {
		tag = tags[0]
	}
	// Amounts can only be typed in Latin digits, so show them that way too.
	if latin, err := tag.SetTypeForKey("nu", "latn"); err == nil {
		tag = latin
	}
	sample := message.NewPrinter(tag).Sprint(number.Decimal(12345678.5))
	digits := digitsRe.FindAllString(sample, -1)
	separators := digitsRe.Split(strings.TrimFunc(sample, func(r rune) bool { return r < '0' || r > '9' }), -1)
	if len(digits) < 4 {
		return NumberFormat{Group: ",", Decimal: ".", Secondary: 3}
	}
	return NumberFormat{
		Group:     separators[1],
		Decimal:   separators[len(separators)-2],
		Secondary: len(digits[len(digits)-3]),
	}
}

func (n NumberFormat) format(minor int64, symbol string) string {
	sign := ""
	if minor < 0 {
		sign = "−"
		minor = -minor
	}
	whole := strconv.FormatInt(minor/100, 10)
	grouped := ""
	for size := 3; len(whole) > size; size = cmp.Or(n.Secondary, 3) {
		grouped = n.Group + whole[len(whole)-size:] + grouped
		whole = whole[:len(whole)-size]
	}
	pence := strconv.FormatInt(100+minor%100, 10)[1:]
	return sign + symbol + whole + grouped + n.Decimal + pence
}

// amountRe matches the amounts in activity entries, which are stored as text.
func amountRe(symbol string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(symbol) + `(\d{1,15})\.(\d{2})\b`)
}

func (n NumberFormat) reformat(re *regexp.Regexp, symbol, text string) string {
	return re.ReplaceAllStringFunc(text, func(s string) string {
		minor, err := strconv.ParseInt(strings.Replace(strings.TrimPrefix(s, symbol), ".", "", 1), 10, 64)
		if err != nil {
			return s
		}
		return n.format(minor, symbol)
	})
}
