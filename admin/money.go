package admin

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// currencyExponent holds the minor-unit exponent of ISO 4217 currencies.
var currencyExponent = map[string]int{
	"AED": 2, "AFN": 2, "ALL": 2, "AMD": 2, "ANG": 2, "AOA": 2, "ARS": 2, "AUD": 2, "AWG": 2, "AZN": 2,
	"BAM": 2, "BBD": 2, "BDT": 2, "BGN": 2, "BHD": 3, "BIF": 0, "BMD": 2, "BND": 2, "BOB": 2, "BRL": 2,
	"BSD": 2, "BTN": 2, "BWP": 2, "BYN": 2, "BZD": 2, "CAD": 2, "CDF": 2, "CHF": 2, "CLF": 4, "CLP": 0,
	"CNY": 2, "COP": 2, "CRC": 2, "CUP": 2, "CVE": 2, "CZK": 2, "DJF": 0, "DKK": 2, "DOP": 2, "DZD": 2,
	"EGP": 2, "ERN": 2, "ETB": 2, "EUR": 2, "FJD": 2, "FKP": 2, "GBP": 2, "GEL": 2, "GHS": 2, "GIP": 2,
	"GMD": 2, "GNF": 0, "GTQ": 2, "GYD": 2, "HKD": 2, "HNL": 2, "HTG": 2, "HUF": 2, "IDR": 2, "ILS": 2,
	"INR": 2, "IQD": 3, "IRR": 2, "ISK": 0, "JMD": 2, "JOD": 3, "JPY": 0, "KES": 2, "KGS": 2, "KHR": 2,
	"KMF": 0, "KPW": 2, "KRW": 0, "KWD": 3, "KYD": 2, "KZT": 2, "LAK": 2, "LBP": 2, "LKR": 2, "LRD": 2,
	"LSL": 2, "LYD": 3, "MAD": 2, "MDL": 2, "MGA": 2, "MKD": 2, "MMK": 2, "MNT": 2, "MOP": 2, "MRU": 2,
	"MUR": 2, "MVR": 2, "MWK": 2, "MXN": 2, "MYR": 2, "MZN": 2, "NAD": 2, "NGN": 2, "NIO": 2, "NOK": 2,
	"NPR": 2, "NZD": 2, "OMR": 3, "PAB": 2, "PEN": 2, "PGK": 2, "PHP": 2, "PKR": 2, "PLN": 2, "PYG": 0,
	"QAR": 2, "RON": 2, "RSD": 2, "RUB": 2, "RWF": 0, "SAR": 2, "SBD": 2, "SCR": 2, "SDG": 2, "SEK": 2,
	"SGD": 2, "SHP": 2, "SLE": 2, "SOS": 2, "SRD": 2, "SSP": 2, "STN": 2, "SVC": 2, "SYP": 2, "SZL": 2,
	"THB": 2, "TJS": 2, "TMT": 2, "TND": 3, "TOP": 2, "TRY": 2, "TTD": 2, "TWD": 2, "TZS": 2, "UAH": 2,
	"UGX": 0, "USD": 2, "UYI": 0, "UYU": 2, "UYW": 4, "UZS": 2, "VES": 2, "VND": 0, "VUV": 0, "WST": 2,
	"XAF": 0, "XCD": 2, "XOF": 0, "XPF": 0, "YER": 2, "ZAR": 2, "ZMW": 2, "ZWG": 2,
}

var currencySymbol = map[string]string{
	"USD": "$", "EUR": "€", "GBP": "£", "JPY": "¥", "CAD": "CA$", "AUD": "A$", "NZD": "NZ$",
	"CNY": "CN¥", "INR": "₹", "KRW": "₩", "MXN": "MX$", "BRL": "R$", "CHF": "CHF ", "HKD": "HK$",
}

func knownCurrency(code string) bool {
	_, ok := currencyExponent[code]
	return ok
}

var errMoneyFormat = errors.New("must be an amount such as 1,234.56")

// parseMoney parses a decimal amount such as "1,234.5" into minor units of
// code, exactly. More decimals than the currency has is an error, never a
// rounding.
func parseMoney(s, code string) (int64, error) {
	exp, ok := currencyExponent[code]
	if !ok {
		return 0, fmt.Errorf("unknown currency %q", code)
	}
	s = strings.TrimSpace(s)
	if sym, ok := currencySymbol[code]; ok {
		s = strings.TrimSpace(strings.TrimPrefix(s, strings.TrimSpace(sym)))
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	s = strings.ReplaceAll(s, ",", "")
	whole, frac, hasDot := strings.Cut(s, ".")
	if whole == "" && frac == "" || strings.ContainsAny(whole+frac, "+- ") {
		return 0, errMoneyFormat
	}
	if hasDot && frac == "" && whole == "" {
		return 0, errMoneyFormat
	}
	if len(frac) > exp {
		if exp == 0 {
			return 0, errors.New("must be a whole amount")
		}
		return 0, fmt.Errorf("must have at most %d decimal places", exp)
	}
	frac += strings.Repeat("0", exp-len(frac))
	digits := whole + frac
	if digits == "" {
		return 0, errMoneyFormat
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, errMoneyFormat
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, errors.New("is too large")
	}
	if neg {
		n = -n
	}
	return n, nil
}

// moneyDecimal writes minor units as a plain decimal, such as 148.00.
func moneyDecimal(minor int64, code string, group bool) string {
	exp := currencyExponent[code]
	neg := minor < 0
	var u uint64
	if neg {
		u = uint64(-(minor + 1)) + 1
	} else {
		u = uint64(minor)
	}
	div := uint64(math.Pow10(exp))
	whole := strconv.FormatUint(u/div, 10)
	if group {
		whole = groupDigits(whole)
	}
	out := whole
	if exp > 0 {
		frac := strconv.FormatUint(u%div, 10)
		out += "." + strings.Repeat("0", exp-len(frac)) + frac
	}
	if neg {
		return "-" + out
	}
	return out
}

func groupDigits(s string) string {
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// formatMoney is the default en-US display, such as $1,234.56.
func formatMoney(minor int64, code string) string {
	s := moneyDecimal(minor, code, true)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	if sym, ok := currencySymbol[code]; ok {
		s = sym + s
	} else {
		s = code + " " + s
	}
	if neg {
		return "-" + s
	}
	return s
}
