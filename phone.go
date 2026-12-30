package main

import (
	"errors"
	"strings"
)

// cleanPhone turns what someone types into digits with a country code. It refuses numbers without one,
// because a wrong guess would message a stranger.
func cleanPhone(in string) (string, error) {
	s := strings.TrimSpace(in)
	plus := strings.HasPrefix(s, "+") || strings.HasPrefix(s, "00")
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0, r == ' ', r == '-', r == '(', r == ')', r == '.', r == '\u00a0':
		default:
			return "", errors.New("that has characters a phone number can't have")
		}
	}
	d := b.String()
	if strings.HasPrefix(s, "00") {
		d = d[2:]
	}
	if !plus {
		return "", errors.New("start with + and the country code, like +91 98765 43210")
	}
	if strings.HasPrefix(d, "0") || len(d) < 8 || len(d) > 15 {
		return "", errors.New("that isn't a complete number with a country code")
	}
	if strings.HasPrefix(d, "91") && (len(d) != 12 || d[2] < '6') {
		return "", errors.New("an Indian mobile number is +91 and 10 digits, starting with 6 to 9")
	}
	return d, nil
}

func prettyPhone(d string) string {
	if strings.HasPrefix(d, "91") && len(d) == 12 {
		return "+91 " + d[2:7] + " " + d[7:]
	}
	return "+" + d
}

// maskPhone is for logs and test messages: enough to recognise, not enough to dial.
func maskPhone(d string) string {
	if len(d) < 5 {
		return "…"
	}
	return "…" + d[len(d)-4:]
}
