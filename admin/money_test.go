package admin

import "testing"

func TestParseMoneyIsExact(t *testing.T) {
	for _, c := range []struct {
		in, code string
		want     int64
		err      bool
	}{
		{"1,234.5", "USD", 123450, false},
		{"$1,234.56", "USD", 123456, false},
		{"0.01", "USD", 1, false},
		{"-12", "USD", -1200, false},
		{".5", "USD", 50, false},
		{"1.234", "USD", 0, true},
		{"1.5", "JPY", 0, true},
		{"1500", "JPY", 1500, false},
		{"1.234", "BHD", 1234, false},
		{"12a", "USD", 0, true},
		{"1e3", "USD", 0, true},
		{"", "USD", 0, true},
		{"92233720368547758.08", "USD", 0, true},
		{"1", "XYZ", 0, true},
	} {
		got, err := parseMoney(c.in, c.code)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("parseMoney(%q, %s) = %d, %v", c.in, c.code, got, err)
		}
	}
}

func TestFormatMoney(t *testing.T) {
	for _, c := range []struct {
		minor int64
		code  string
		want  string
	}{
		{123456, "USD", "$1,234.56"},
		{-4980, "USD", "-$49.80"},
		{5, "USD", "$0.05"},
		{1500, "JPY", "¥1,500"},
		{1234, "BHD", "BHD 1.234"},
		{-9223372036854775808, "USD", "-$92,233,720,368,547,758.08"},
	} {
		if got := formatMoney(c.minor, c.code); got != c.want {
			t.Errorf("formatMoney(%d, %s) = %q, want %q", c.minor, c.code, got, c.want)
		}
	}
	if got := moneyDecimal(14800, "USD", false); got != "148.00" {
		t.Errorf("moneyDecimal = %q", got)
	}
}

func TestOnColorPicksTheReadableText(t *testing.T) {
	for c, want := range map[string]string{"#18181b": "#ffffff", "#fafafa": "#09090b", "#0e7490": "#ffffff", "#22d3ee": "#09090b", "#fff": "#09090b"} {
		if got := onColor(c); got != want {
			t.Errorf("onColor(%s) = %s, want %s", c, got, want)
		}
	}
}
