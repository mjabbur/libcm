package vm

import (
	"strings"
	"unicode/utf8"
)

func isASCIIWTF8(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func appendSurrogateWTF8(buf []byte, u uint16) []byte {
	return append(buf,
		0xE0|byte(u>>12),
		0x80|byte((u>>6)&0x3F),
		0x80|byte(u&0x3F),
	)
}

func bufEndsWithHighSurrogateWTF8(buf []byte) (uint32, bool) {
	n := len(buf)
	if n >= 3 && buf[n-3] == 0xED && buf[n-2] >= 0xA0 && buf[n-2] <= 0xAF && buf[n-1] >= 0x80 && buf[n-1] <= 0xBF {
		hi := 0xD000 | (uint32(buf[n-2]&0x3F) << 6) | uint32(buf[n-1]&0x3F)
		return hi, true
	}
	return 0, false
}

// AppendCodePointWTF8 appends cp (0..0x10FFFF, including unpaired surrogates
// 0xD800..0xDFFF) to buf in canonical WTF-8. If buf ends with a high surrogate
// and cp is a low surrogate, the pair is merged into a 4-byte UTF-8 rune.
func AppendCodePointWTF8(buf []byte, cp rune) []byte {
	if cp >= 0xDC00 && cp <= 0xDFFF {
		if hi, ok := bufEndsWithHighSurrogateWTF8(buf); ok {
			buf = buf[:len(buf)-3]
			astral := rune(0x10000 + ((hi - 0xD800) << 10) + (uint32(cp) - 0xDC00))
			return utf8.AppendRune(buf, astral)
		}
		return appendSurrogateWTF8(buf, uint16(cp))
	}
	if cp >= 0xD800 && cp <= 0xDBFF {
		return appendSurrogateWTF8(buf, uint16(cp))
	}
	return utf8.AppendRune(buf, cp)
}

func appendUTF16UnitWTF8(buf []byte, u uint16) []byte {
	return AppendCodePointWTF8(buf, rune(u))
}

// EncodeUTF16ToWTF8 converts ECMAScript UTF-16 code units into canonical WTF-8,
// pairing adjacent high+low surrogates into 4-byte UTF-8 sequences and encoding
// unpaired surrogates as 3-byte WTF-8 sequences (0xED 0xA0..0xBF 0x80..0xBF).
func EncodeUTF16ToWTF8(u16 []uint16) string {
	if len(u16) == 0 {
		return ""
	}
	ascii := true
	for _, c := range u16 {
		if c >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		buf := make([]byte, len(u16))
		for i, c := range u16 {
			buf[i] = byte(c)
		}
		return string(buf)
	}
	buf := make([]byte, 0, len(u16)*3)
	for i := 0; i < len(u16); i++ {
		c := u16[i]
		if c < 0x80 {
			buf = append(buf, byte(c))
			continue
		}
		if c >= 0xD800 && c <= 0xDBFF && i+1 < len(u16) {
			lo := u16[i+1]
			if lo >= 0xDC00 && lo <= 0xDFFF {
				cp := rune(0x10000 + ((uint32(c) - 0xD800) << 10) + (uint32(lo) - 0xDC00))
				buf = utf8.AppendRune(buf, cp)
				i++
				continue
			}
		}
		if c >= 0xD800 && c <= 0xDFFF {
			buf = appendSurrogateWTF8(buf, c)
			continue
		}
		buf = utf8.AppendRune(buf, rune(c))
	}
	return string(buf)
}

func wtf8LenUTF16(s string) int {
	return utf16Len(s)
}

func decodeWTF8ToUTF16(s string) []uint16 {
	if len(s) == 0 {
		return nil
	}
	if isASCIIWTF8(s) {
		u16 := make([]uint16, len(s))
		for i := 0; i < len(s); i++ {
			u16[i] = uint16(s[i])
		}
		return u16
	}
	u16 := make([]uint16, 0, len(s))
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		if r > 0xFFFF {
			r -= 0x10000
			u16 = append(u16, uint16(0xD800+(r>>10)), uint16(0xDC00+(r&0x3FF)))
		} else {
			u16 = append(u16, uint16(r))
		}
		pos += sz
	}
	return u16
}

// UTF16UnitAt returns the UTF-16 code unit at 0-based UTF-16 index idx.
func UTF16UnitAt(s string, idx int) (uint16, bool) {
	if idx < 0 {
		return 0, false
	}
	if isASCIIWTF8(s) {
		if idx >= len(s) {
			return 0, false
		}
		return uint16(s[idx]), true
	}
	cur := 0
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		if r > 0xFFFF {
			if cur == idx {
				return uint16(0xD800 + ((r - 0x10000) >> 10)), true
			}
			if cur+1 == idx {
				return uint16(0xDC00 + ((r - 0x10000) & 0x3FF)), true
			}
			cur += 2
		} else {
			if cur == idx {
				return uint16(r), true
			}
			cur++
		}
		pos += sz
	}
	return 0, false
}

func codePointAtWTF8(s string, idx int) (rune, bool) {
	if idx < 0 {
		return 0, false
	}
	if isASCIIWTF8(s) {
		if idx >= len(s) {
			return 0, false
		}
		return rune(s[idx]), true
	}
	cur := 0
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		if r > 0xFFFF {
			if cur == idx {
				return r, true
			}
			if cur+1 == idx {
				return rune(0xDC00 + ((r - 0x10000) & 0x3FF)), true
			}
			cur += 2
		} else {
			if cur == idx {
				return r, true
			}
			cur++
		}
		pos += sz
	}
	return 0, false
}

// SliceWTF8ByUTF16 slices WTF-8 string s by UTF-16 code-unit indices [start:end],
// splitting astral 4-byte runes into 3-byte WTF-8 surrogates when needed.
func SliceWTF8ByUTF16(s string, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end <= start || len(s) == 0 {
		return ""
	}
	if isASCIIWTF8(s) {
		if start >= len(s) {
			return ""
		}
		if end > len(s) {
			end = len(s)
		}
		return s[start:end]
	}

	var leadHalf uint16
	var trailHalf uint16
	startByte := -1
	endByte := -1
	cur := 0
	for pos := 0; pos < len(s); {
		if cur == start && startByte < 0 {
			startByte = pos
		}
		if cur == end {
			endByte = pos
			break
		}
		r, sz := decodeWTF8Unit(s, pos)
		if r > 0xFFFF {
			if cur+1 == start && startByte < 0 {
				leadHalf = uint16(0xDC00 + ((r - 0x10000) & 0x3FF))
				startByte = pos + sz
			}
			if cur+1 == end {
				trailHalf = uint16(0xD800 + ((r - 0x10000) >> 10))
				endByte = pos
				break
			}
			cur += 2
		} else {
			cur++
		}
		pos += sz
	}
	if startByte < 0 {
		return ""
	}
	if endByte < 0 {
		endByte = len(s)
	}
	if leadHalf == 0 && trailHalf == 0 {
		if endByte <= startByte {
			return ""
		}
		return s[startByte:endByte]
	}
	var buf []byte
	if leadHalf != 0 {
		buf = appendSurrogateWTF8(buf, leadHalf)
	}
	if endByte > startByte {
		buf = append(buf, s[startByte:endByte]...)
	}
	if trailHalf != 0 {
		if hi, ok := bufEndsWithHighSurrogateWTF8(buf); ok {
			// Cannot happen when trailHalf is high, included for completeness.
			_ = hi
		}
		buf = appendSurrogateWTF8(buf, trailHalf)
	}
	return string(buf)
}

func isWellFormedWTF8(s string) bool {
	if isASCIIWTF8(s) {
		return true
	}
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		if (r >= 0xD800 && r <= 0xDFFF) || (r == utf8.RuneError && sz == 1) {
			return false
		}
		pos += sz
	}
	return true
}

func toWellFormedWTF8(s string) string {
	if isWellFormedWTF8(s) {
		return s
	}
	buf := make([]byte, 0, len(s))
	lastCopy := 0
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		if (r >= 0xD800 && r <= 0xDFFF) || (r == utf8.RuneError && sz == 1) {
			if lastCopy < pos {
				buf = append(buf, s[lastCopy:pos]...)
			}
			buf = append(buf, "\uFFFD"...)
			pos += sz
			lastCopy = pos
			continue
		}
		pos += sz
	}
	if lastCopy < len(s) {
		buf = append(buf, s[lastCopy:]...)
	}
	return string(buf)
}

// indexUTF16Slice searches for needle in haystack starting at UTF-16 code-unit
// index start, charging fuel via charge (if non-nil) proportional to scanned units.
func indexUTF16Slice(haystack, needle []uint16, start int, charge func(uint64) error) (int, error) {
	if start < 0 {
		start = 0
	}
	if start > len(haystack) {
		return -1, nil
	}
	if len(needle) == 0 {
		return start, nil
	}
	limit := len(haystack) - len(needle)
	first := needle[0]
	var pending uint64
	for i := start; i <= limit; i++ {
		pending++
		if haystack[i] == first {
			match := true
			for j := 1; j < len(needle); j++ {
				pending++
				if haystack[i+j] != needle[j] {
					match = false
					break
				}
			}
			if match {
				if charge != nil && pending > 0 {
					if err := charge(1 + pending/32); err != nil {
						return -1, err
					}
				}
				return i, nil
			}
		}
		if charge != nil && pending >= 64 {
			ticks := pending >> 5
			pending &= 31
			if err := charge(ticks); err != nil {
				return -1, err
			}
		}
	}
	if charge != nil && pending > 0 {
		if err := charge(1 + pending/32); err != nil {
			return -1, err
		}
	}
	return -1, nil
}

func wtf8IndexUTF16(s, search string, startU16 int) int {
	if startU16 < 0 {
		startU16 = 0
	}
	if isASCIIWTF8(s) && isASCIIWTF8(search) {
		if startU16 > len(s) {
			return -1
		}
		if search == "" {
			return startU16
		}
		idx := strings.Index(s[startU16:], search)
		if idx < 0 {
			return -1
		}
		return startU16 + idx
	}
	u16S := decodeWTF8ToUTF16(s)
	if startU16 > len(u16S) {
		return -1
	}
	u16Sub := decodeWTF8ToUTF16(search)
	idx, _ := indexUTF16Slice(u16S, u16Sub, startU16, nil)
	return idx
}

func wtf8LastIndexUTF16(s, search string, maxPosU16 int) int {
	if isASCIIWTF8(s) && isASCIIWTF8(search) {
		if maxPosU16 < 0 {
			maxPosU16 = 0
		}
		if maxPosU16 > len(s) {
			maxPosU16 = len(s)
		}
		if search == "" {
			return maxPosU16
		}
		end := maxPosU16 + len(search)
		if end > len(s) {
			end = len(s)
		}
		return strings.LastIndex(s[:end], search)
	}
	u16S := decodeWTF8ToUTF16(s)
	if maxPosU16 < 0 {
		maxPosU16 = 0
	}
	if maxPosU16 > len(u16S) {
		maxPosU16 = len(u16S)
	}
	u16Sub := decodeWTF8ToUTF16(search)
	if len(u16Sub) == 0 {
		return maxPosU16
	}
	if len(u16Sub) > len(u16S) {
		return -1
	}
	start := maxPosU16
	if start > len(u16S)-len(u16Sub) {
		start = len(u16S) - len(u16Sub)
	}
	for i := start; i >= 0; i-- {
		if u16S[i] == u16Sub[0] {
			match := true
			for j := 1; j < len(u16Sub); j++ {
				if u16S[i+j] != u16Sub[j] {
					match = false
					break
				}
			}
			if match {
				return i
			}
		}
	}
	return -1
}
