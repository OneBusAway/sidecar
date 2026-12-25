// Package jsonnum parses exact integers from JSON number tokens without
// passing through binary floating-point rounding.
package jsonnum

import (
	"strconv"
	"strings"
)

// MaxSafeInt is the largest integer magnitude (2^53 - 1) below 2^53, where
// every JSON number remains unambiguously distinct under IEEE-754 float64
// decoders.
const MaxSafeInt int64 = (1 << 53) - 1

type numberParts struct {
	neg           bool
	intPart       string
	fracPart      string
	exp           int64
	expOutOfRange bool
}

// ParseInt64 parses an RFC 8259 JSON number token into an exact int64 without
// float64 conversion. Fractional numbers (including values within 1 ulp of an
// integer or subnormal exponents such as "1e-400") and values outside the signed
// 64-bit integer range return (0, false), while integral forms (such as "21.0",
// "1e3", or "0e-400") succeed when exact.
func ParseInt64(token string) (int64, bool) {
	parts, ok := splitJSONNumber(token)
	if !ok {
		return 0, false
	}
	firstNZ, lastNZ := nonZeroSpan(parts.intPart, parts.fracPart)
	if firstNZ < 0 {
		return 0, true
	}
	if parts.expOutOfRange {
		return 0, false
	}
	scale, ok := intScale(parts, firstNZ, lastNZ)
	if !ok {
		return 0, false
	}
	return buildScaledInt64(parts, firstNZ, lastNZ, scale)
}

func splitJSONNumber(token string) (numberParts, bool) {
	var p numberParts
	if token == "" {
		return p, false
	}
	if token[0] == '-' {
		p.neg = true
		token = token[1:]
		if token == "" {
			return p, false
		}
	}

	mantissa := token
	if i := strings.IndexAny(token, "eE"); i >= 0 {
		mantissa = token[:i]
		var expOK bool
		p.exp, p.expOutOfRange, expOK = parseExponent(token[i+1:])
		if !expOK {
			return p, false
		}
	}

	p.intPart, p.fracPart = mantissa, ""
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		p.intPart = mantissa[:dot]
		p.fracPart = mantissa[dot+1:]
		if p.fracPart == "" {
			return p, false
		}
	}
	if !validMantissa(p.intPart, p.fracPart) {
		return p, false
	}
	return p, true
}

func parseExponent(expStr string) (exp int64, outOfRange, ok bool) {
	if !isSignedDigits(expStr) {
		return 0, false, false
	}
	val, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return 0, true, true
	}
	return val, false, true
}

func validMantissa(intPart, fracPart string) bool {
	if intPart == "" || (len(intPart) > 1 && intPart[0] == '0') {
		return false
	}
	return allDigits(intPart) && allDigits(fracPart)
}

func intScale(p numberParts, firstNZ, lastNZ int) (int64, bool) {
	sigLen := lastNZ - firstNZ + 1
	if sigLen > 19 {
		return 0, false
	}
	// Any non-zero value with exp < -len(intPart) has magnitude strictly < 1
	// and cannot be an integer; exp > 20 + len(fracPart) is >= 10^21 and
	// overflows int64.
	if p.exp < -int64(len(p.intPart)) || p.exp > int64(20)+int64(len(p.fracPart)) {
		return 0, false
	}
	scale := p.exp + int64(len(p.intPart)) - int64(lastNZ+1)
	if scale < 0 || scale > 19 || int64(sigLen)+scale > 19 {
		return 0, false
	}
	return scale, true
}

func buildScaledInt64(p numberParts, firstNZ, lastNZ int, scale int64) (int64, bool) {
	var buf [21]byte
	pos := 0
	if p.neg {
		buf[pos] = '-'
		pos++
	}
	totalIntLen := len(p.intPart)
	for i := firstNZ; i <= lastNZ; i++ {
		if i < totalIntLen {
			buf[pos] = p.intPart[i]
		} else {
			buf[pos] = p.fracPart[i-totalIntLen]
		}
		pos++
	}
	for range scale {
		buf[pos] = '0'
		pos++
	}
	n, err := strconv.ParseInt(string(buf[:pos]), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func nonZeroSpan(intPart, fracPart string) (first, last int) {
	first, last = -1, -1
	for i := 0; i < len(intPart); i++ {
		if intPart[i] != '0' {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	base := len(intPart)
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] != '0' {
			if first < 0 {
				first = base + i
			}
			last = base + i
		}
	}
	return first, last
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSignedDigits(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '+' || s[0] == '-' {
		s = s[1:]
	}
	return s != "" && allDigits(s)
}
