package devtls

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// parsePlist decodes an XML property list into map[string]any, []any,
// string, int64, float64, bool, []byte, and time.Time values.
func parsePlist(b []byte) (any, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	var root any
	seenPlist, done := false, false
	for {
		tok, err := d.Token()
		if err == io.EOF && done {
			return root, nil
		}
		if err != nil {
			return nil, fmt.Errorf("plist: %w", err)
		}
		switch tok := tok.(type) {
		case xml.StartElement:
			switch {
			case !seenPlist && tok.Name.Local == "plist":
				seenPlist = true
			case seenPlist && !done && root == nil:
				if root, err = plistValue(d, tok); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("plist: unexpected <%s>", tok.Name.Local)
			}
		case xml.EndElement:
			if tok.Name.Local != "plist" || root == nil {
				return nil, fmt.Errorf("plist: unexpected </%s>", tok.Name.Local)
			}
			done = true
		case xml.CharData:
			if len(bytes.TrimSpace(tok)) > 0 {
				return nil, errors.New("plist: text outside a value")
			}
		}
	}
}

func plistValue(d *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		return plistDict(d)
	case "array":
		var arr []any
		for {
			tok, err := plistNext(d)
			if err != nil {
				return nil, err
			}
			switch tok := tok.(type) {
			case xml.StartElement:
				v, err := plistValue(d, tok)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			case xml.EndElement:
				if arr == nil {
					arr = []any{}
				}
				return arr, nil
			}
		}
	case "true", "false":
		if err := d.Skip(); err != nil {
			return nil, fmt.Errorf("plist: %w", err)
		}
		return start.Name.Local == "true", nil
	}
	var text string
	if err := d.DecodeElement(&text, &start); err != nil {
		return nil, fmt.Errorf("plist: %w", err)
	}
	switch start.Name.Local {
	case "string":
		return text, nil
	case "date":
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(text))
		if err != nil {
			return nil, fmt.Errorf("plist: date %q", text)
		}
		return t, nil
	case "integer":
		s := strings.TrimSpace(text)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, nil
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("plist: integer %q", s)
		}
		return int64(n), nil
	case "real":
		f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return nil, fmt.Errorf("plist: real %q", text)
		}
		return f, nil
	case "data":
		b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
		if err != nil {
			return nil, fmt.Errorf("plist: data: %w", err)
		}
		return b, nil
	}
	return nil, fmt.Errorf("plist: unknown element <%s>", start.Name.Local)
}

func plistDict(d *xml.Decoder) (map[string]any, error) {
	m := map[string]any{}
	var key *string
	for {
		tok, err := plistNext(d)
		if err != nil {
			return nil, err
		}
		switch tok := tok.(type) {
		case xml.EndElement:
			if key != nil {
				return nil, fmt.Errorf("plist: key %q has no value", *key)
			}
			return m, nil
		case xml.StartElement:
			if key == nil {
				if tok.Name.Local != "key" {
					return nil, fmt.Errorf("plist: <%s> where a dict key belongs", tok.Name.Local)
				}
				var k string
				if err := d.DecodeElement(&k, &tok); err != nil {
					return nil, fmt.Errorf("plist: %w", err)
				}
				if _, dup := m[k]; dup {
					return nil, fmt.Errorf("plist: duplicate key %q", k)
				}
				key = &k
				continue
			}
			v, err := plistValue(d, tok)
			if err != nil {
				return nil, err
			}
			m[*key], key = v, nil
		}
	}
}

// plistNext is the next element boundary inside a dict or an array.
func plistNext(d *xml.Decoder) (xml.Token, error) {
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("plist: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement, xml.EndElement:
			return t, nil
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return nil, errors.New("plist: text between values")
			}
		}
	}
}
