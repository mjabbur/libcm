package jsregexp

import (
	"strings"
	"unicode/utf8"
)

// IsLeadSurrogate reports whether u is a UTF-16 high (lead) surrogate (0xD800..0xDBFF).
func IsLeadSurrogate(u uint16) bool {
	return u >= 0xD800 && u <= 0xDBFF
}

// IsTrailSurrogate reports whether u is a UTF-16 low (trail) surrogate (0xDC00..0xDFFF).
func IsTrailSurrogate(u uint16) bool {
	return u >= 0xDC00 && u <= 0xDFFF
}

// DecodeWTF8ToUTF16 decodes a WTF-8 string into ECMAScript UTF-16 code units.
// Valid 4-byte astral UTF-8 sequences are split into surrogate pairs, and
// 3-byte WTF-8 lone surrogates (0xED 0xA0..0xBF 0x80..0xBF) are preserved as
// single uint16 code units.
func DecodeWTF8ToUTF16(s string) (u16 []uint16, asciiOnly bool) {
	return DecodeWTF8ToUTF16Into(s, nil)
}

// DecodeWTF8ToUTF16Into decodes WTF-8 into dst[:0] if cap(dst) >= len(s),
// avoiding heap allocation when a stack buffer is supplied.
func DecodeWTF8ToUTF16Into(s string, dst []uint16) (u16 []uint16, asciiOnly bool) {
	n := len(s)
	if n == 0 {
		return nil, true
	}
	// Fast scan for pure ASCII.
	isASCII := true
	for i := 0; i < n; i++ {
		if s[i] >= 0x80 {
			isASCII = false
			break
		}
	}
	if cap(dst) >= n {
		u16 = dst[:0]
	} else {
		u16 = make([]uint16, 0, n)
	}
	if isASCII {
		u16 = u16[:n]
		for i := 0; i < n; i++ {
			u16[i] = uint16(s[i])
		}
		return u16, true
	}

	for i := 0; i < n; {
		b0 := s[i]
		if b0 < 0x80 {
			u16 = append(u16, uint16(b0))
			i++
			continue
		}
		if b0 >= 0xC2 && b0 <= 0xDF && i+1 < n {
			b1 := s[i+1]
			if (b1 & 0xC0) == 0x80 {
				cp := uint32(b0&0x1F)<<6 | uint32(b1&0x3F)
				if cp >= 0x80 {
					u16 = append(u16, uint16(cp))
					i += 2
					continue
				}
			}
		} else if b0 >= 0xE0 && b0 <= 0xEF && i+2 < n {
			b1 := s[i+1]
			b2 := s[i+2]
			if (b1&0xC0) == 0x80 && (b2&0xC0) == 0x80 {
				cp := uint32(b0&0x0F)<<12 | uint32(b1&0x3F)<<6 | uint32(b2&0x3F)
				// Accepts both regular BMP (>=0x800) and WTF-8 surrogates (0xD800..0xDFFF).
				if cp >= 0x800 {
					u16 = append(u16, uint16(cp))
					i += 3
					continue
				}
			}
		} else if b0 >= 0xF0 && b0 <= 0xF4 && i+3 < n {
			b1 := s[i+1]
			b2 := s[i+2]
			b3 := s[i+3]
			if (b1&0xC0) == 0x80 && (b2&0xC0) == 0x80 && (b3&0xC0) == 0x80 {
				cp := uint32(b0&0x07)<<18 | uint32(b1&0x3F)<<12 | uint32(b2&0x3F)<<6 | uint32(b3&0x3F)
				if cp >= 0x10000 && cp <= 0x10FFFF {
					cp -= 0x10000
					u16 = append(u16, uint16(0xD800+(cp>>10)), uint16(0xDC00+(cp&0x3FF)))
					i += 4
					continue
				}
			}
		}
		// Malformed UTF-8 fallback.
		u16 = append(u16, 0xFFFD)
		i++
	}
	return u16, false
}

// EncodeUTF16ToWTF8 converts UTF-16 code units back to canonical WTF-8.
// Adjacent lead+trail surrogates are merged into 4-byte UTF-8, while lone
// surrogates are emitted as 3-byte WTF-8 sequences.
func EncodeUTF16ToWTF8(u16 []uint16) string {
	if len(u16) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(u16))
	var buf [utf8.UTFMax]byte
	for i := 0; i < len(u16); i++ {
		c := u16[i]
		if c < 0x80 {
			sb.WriteByte(byte(c))
			continue
		}
		if IsLeadSurrogate(c) && i+1 < len(u16) && IsTrailSurrogate(u16[i+1]) {
			cp := rune(0x10000 + (uint32(c-0xD800) << 10) + uint32(u16[i+1]-0xDC00))
			n := utf8.EncodeRune(buf[:], cp)
			sb.Write(buf[:n])
			i++
			continue
		}
		if c >= 0xD800 && c <= 0xDFFF {
			// Encode lone surrogate as 3-byte WTF-8.
			sb.WriteByte(byte(0xE0 | (c >> 12)))
			sb.WriteByte(byte(0x80 | ((c >> 6) & 0x3F)))
			sb.WriteByte(byte(0x80 | (c & 0x3F)))
			continue
		}
		n := utf8.EncodeRune(buf[:], rune(c))
		sb.Write(buf[:n])
	}
	return sb.String()
}

// DecodeCodePointAt returns the code point (or code unit when unicode==false) at pos,
// along with its UTF-16 code unit width (1 or 2). Returns (0, 0) if pos >= len(u16).
func DecodeCodePointAt(u16 []uint16, pos int, unicode bool) (cp uint32, width int) {
	if pos < 0 || pos >= len(u16) {
		return 0, 0
	}
	c1 := u16[pos]
	if !unicode || !IsLeadSurrogate(c1) || pos+1 >= len(u16) {
		return uint32(c1), 1
	}
	c2 := u16[pos+1]
	if IsTrailSurrogate(c2) {
		return 0x10000 + (uint32(c1-0xD800) << 10) + uint32(c2-0xDC00), 2
	}
	return uint32(c1), 1
}

// DecodeCodePointBefore returns the code point (or code unit when unicode==false)
// immediately preceding pos, along with its UTF-16 code unit width (1 or 2).
// Returns (0, 0) if pos <= 0.
func DecodeCodePointBefore(u16 []uint16, pos int, unicode bool) (cp uint32, width int) {
	if pos <= 0 || pos > len(u16) {
		return 0, 0
	}
	c2 := u16[pos-1]
	if !unicode || !IsTrailSurrogate(c2) || pos < 2 {
		return uint32(c2), 1
	}
	c1 := u16[pos-2]
	if IsLeadSurrogate(c1) {
		return 0x10000 + (uint32(c1-0xD800) << 10) + uint32(c2-0xDC00), 2
	}
	return uint32(c2), 1
}

// AdvanceStringIndex implements ES262 AdvanceStringIndex(S, index, unicode).
func AdvanceStringIndex(u16 []uint16, pos int, unicode bool) int {
	if !unicode {
		return pos + 1
	}
	if pos+1 >= len(u16) {
		return pos + 1
	}
	if IsLeadSurrogate(u16[pos]) && IsTrailSurrogate(u16[pos+1]) {
		return pos + 2
	}
	return pos + 1
}
