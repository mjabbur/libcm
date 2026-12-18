package jsregexp

import (
	"strings"
	"unicode"
)

var (
	asciiFoldTable     [128]uint32
	nonUnicodeFoldSets map[uint32][]uint32
)

func init() {
	for c := uint32(0); c < 128; c++ {
		asciiFoldTable[c] = canonicalizeUnicodeSlow(c)
	}
	groups := make(map[uint32][]uint32, 2048)
	for c := uint32(0x80); c <= 0xFFFF; c++ {
		canon := canonicalizeNonUnicode(c)
		groups[canon] = append(groups[canon], c)
	}
	nonUnicodeFoldSets = make(map[uint32][]uint32, 1024)
	for canon, members := range groups {
		if len(members) > 1 {
			nonUnicodeFoldSets[canon] = members
		}
	}
}

func canonicalizeUnicodeSlow(ch uint32) uint32 {
	if ch > 0x10FFFF || (ch >= 0xD800 && ch <= 0xDFFF) {
		return ch
	}
	cur := rune(ch)
	next := unicode.SimpleFold(cur)
	if next == cur {
		return ch
	}
	for next > cur {
		cur = next
		next = unicode.SimpleFold(cur)
	}
	return uint32(next)
}

func canonicalizeNonUnicode(ch uint32) uint32 {
	if ch < 128 {
		if ch >= 'a' && ch <= 'z' {
			return ch - 'a' + 'A'
		}
		return ch
	}
	if ch > 0xFFFF {
		return ch
	}
	u := uint32(unicode.ToUpper(rune(ch)))
	if u < 128 || u > 0xFFFF {
		return ch
	}
	return u
}

// Canonicalize implements ES262 §22.2.2.8.2 Canonicalize(rer, ch).
func Canonicalize(ch uint32, unicodeMode bool) uint32 {
	if !unicodeMode {
		return canonicalizeNonUnicode(ch)
	}
	if ch < 128 {
		return asciiFoldTable[ch]
	}
	return canonicalizeUnicodeSlow(ch)
}

// AnyFoldMatches calls pred for each character in ch's canonical equivalence
// class under the given unicodeMode, returning true if any call returns true.
func AnyFoldMatches(ch uint32, unicodeMode bool, pred func(uint32) bool) bool {
	if !unicodeMode {
		if ch < 128 {
			if pred(ch) {
				return true
			}
			lower := ch | 0x20
			if lower >= 'a' && lower <= 'z' {
				return pred(ch ^ 0x20)
			}
			return false
		}
		canon := canonicalizeNonUnicode(ch)
		if members, ok := nonUnicodeFoldSets[canon]; ok {
			for _, m := range members {
				if pred(m) {
					return true
				}
			}
			return false
		}
		return pred(ch)
	}

	if ch > 0x10FFFF || (ch >= 0xD800 && ch <= 0xDFFF) {
		return pred(ch)
	}
	cur := rune(ch)
	for {
		if pred(uint32(cur)) {
			return true
		}
		next := unicode.SimpleFold(cur)
		if next == rune(ch) {
			return false
		}
		cur = next
	}
}

// IsLineTerminator reports whether cp is an ECMAScript LineTerminator
// (\n, \r, \u2028, \u2029).
func IsLineTerminator(cp uint32) bool {
	return cp == '\n' || cp == '\r' || cp == 0x2028 || cp == 0x2029
}

// IsWhiteSpaceOrLineTerm implements ES262 \s (WhiteSpace | LineTerminator).
func IsWhiteSpaceOrLineTerm(cp uint32) bool {
	if cp <= 0x20 {
		return cp == ' ' || cp == '\t' || cp == '\n' || cp == '\v' || cp == '\f' || cp == '\r'
	}
	if cp == 0x00A0 || cp == 0xFEFF || cp == 0x2028 || cp == 0x2029 {
		return true
	}
	if cp > 0x10FFFF {
		return false
	}
	return unicode.Is(unicode.Zs, rune(cp))
}

// IsWordChar implements ES262 WordCharacters(rer) (\w / \b).
func IsWordChar(cp uint32, ignoreCase, unicodeMode bool) bool {
	if (cp >= 'a' && cp <= 'z') || (cp >= 'A' && cp <= 'Z') || (cp >= '0' && cp <= '9') || cp == '_' {
		return true
	}
	if ignoreCase && unicodeMode {
		return cp == 0x017F || cp == 0x212A
	}
	return false
}

// IsRegExpIDStart reports whether cp is valid at the start of an ES262 GroupName.
func IsRegExpIDStart(cp uint32) bool {
	if (cp >= 'a' && cp <= 'z') || (cp >= 'A' && cp <= 'Z') || cp == '$' || cp == '_' {
		return true
	}
	if cp < 128 || cp > 0x10FFFF {
		return false
	}
	r := rune(cp)
	return unicode.IsOneOf([]*unicode.RangeTable{unicode.L, unicode.Nl, unicode.Other_ID_Start}, r) &&
		!unicode.IsOneOf([]*unicode.RangeTable{unicode.Pattern_Syntax, unicode.Pattern_White_Space}, r)
}

// IsRegExpIDPart reports whether cp is valid after the first char of an ES262 GroupName.
func IsRegExpIDPart(cp uint32) bool {
	if IsRegExpIDStart(cp) || (cp >= '0' && cp <= '9') || cp == 0x200C || cp == 0x200D {
		return true
	}
	if cp < 128 || cp > 0x10FFFF {
		return false
	}
	r := rune(cp)
	return unicode.IsOneOf([]*unicode.RangeTable{unicode.Mn, unicode.Mc, unicode.Nd, unicode.Pc, unicode.Other_ID_Continue}, r) &&
		!unicode.IsOneOf([]*unicode.RangeTable{unicode.Pattern_Syntax, unicode.Pattern_White_Space}, r)
}

// UnicodePropMatcher tests whether a code point belongs to a Unicode property.
type UnicodePropMatcher struct {
	Name   string
	Invert bool
	pred   func(cp uint32) bool
}

// Matches tests cp against the property WITHOUT applying outer class negation or
// ignoreCase folding (callers apply AnyFoldMatches when ignoreCase is active).
func (m UnicodePropMatcher) Matches(cp uint32) bool {
	if cp > 0x10FFFF {
		return false
	}
	res := m.pred(cp)
	if m.Invert {
		return !res
	}
	return res
}

var generalCategoryAliases = map[string]*unicode.RangeTable{
	"L":                     unicode.L,
	"Letter":                unicode.L,
	"LC":                    unicode.LC,
	"Cased_Letter":          unicode.LC,
	"Lu":                    unicode.Lu,
	"Uppercase_Letter":      unicode.Lu,
	"Ll":                    unicode.Ll,
	"Lowercase_Letter":      unicode.Ll,
	"Lt":                    unicode.Lt,
	"Titlecase_Letter":      unicode.Lt,
	"Lm":                    unicode.Lm,
	"Modifier_Letter":       unicode.Lm,
	"Lo":                    unicode.Lo,
	"Other_Letter":          unicode.Lo,
	"M":                     unicode.M,
	"Mark":                  unicode.M,
	"Combining_Mark":        unicode.M,
	"Mn":                    unicode.Mn,
	"Nonspacing_Mark":       unicode.Mn,
	"Mc":                    unicode.Mc,
	"Spacing_Mark":          unicode.Mc,
	"Me":                    unicode.Me,
	"Enclosing_Mark":        unicode.Me,
	"N":                     unicode.N,
	"Number":                unicode.N,
	"Nd":                    unicode.Nd,
	"Decimal_Number":        unicode.Nd,
	"digit":                 unicode.Nd,
	"Nl":                    unicode.Nl,
	"Letter_Number":         unicode.Nl,
	"No":                    unicode.No,
	"Other_Number":          unicode.No,
	"P":                     unicode.P,
	"Punctuation":           unicode.P,
	"punct":                 unicode.P,
	"Pc":                    unicode.Pc,
	"Connector_Punctuation": unicode.Pc,
	"Pd":                    unicode.Pd,
	"Dash_Punctuation":      unicode.Pd,
	"Ps":                    unicode.Ps,
	"Open_Punctuation":      unicode.Ps,
	"Pe":                    unicode.Pe,
	"Close_Punctuation":     unicode.Pe,
	"Pi":                    unicode.Pi,
	"Initial_Punctuation":   unicode.Pi,
	"Pf":                    unicode.Pf,
	"Final_Punctuation":     unicode.Pf,
	"Po":                    unicode.Po,
	"Other_Punctuation":     unicode.Po,
	"S":                     unicode.S,
	"Symbol":                unicode.S,
	"Sm":                    unicode.Sm,
	"Math_Symbol":           unicode.Sm,
	"Sc":                    unicode.Sc,
	"Currency_Symbol":       unicode.Sc,
	"Sk":                    unicode.Sk,
	"Modifier_Symbol":       unicode.Sk,
	"So":                    unicode.So,
	"Other_Symbol":          unicode.So,
	"Z":                     unicode.Z,
	"Separator":             unicode.Z,
	"Zs":                    unicode.Zs,
	"Space_Separator":       unicode.Zs,
	"Zl":                    unicode.Zl,
	"Line_Separator":        unicode.Zl,
	"Zp":                    unicode.Zp,
	"Paragraph_Separator":   unicode.Zp,
	"C":                     unicode.C,
	"Other":                 unicode.C,
	"Cc":                    unicode.Cc,
	"Control":               unicode.Cc,
	"cntrl":                 unicode.Cc,
	"Cf":                    unicode.Cf,
	"Format":                unicode.Cf,
	"Cs":                    unicode.Cs,
	"Surrogate":             unicode.Cs,
	"Co":                    unicode.Co,
	"Private_Use":           unicode.Co,
	"Cn":                    unicode.Cn,
	"Unassigned":            unicode.Cn,
}

var scriptAliases = map[string]string{
	"Adlm": "Adlam",
	"Aghb": "Caucasian_Albanian",
	"Ahom": "Ahom",
	"Arab": "Arabic",
	"Armi": "Imperial_Aramaic",
	"Armn": "Armenian",
	"Avst": "Avestan",
	"Bali": "Balinese",
	"Bamu": "Bamum",
	"Bass": "Bassa_Vah",
	"Batk": "Batak",
	"Beng": "Bengali",
	"Bhks": "Bhaiksuki",
	"Bopo": "Bopomofo",
	"Brah": "Brahmi",
	"Brai": "Braille",
	"Bugi": "Buginese",
	"Buhd": "Buhid",
	"Cakm": "Chakma",
	"Cans": "Canadian_Aboriginal",
	"Cari": "Carian",
	"Cham": "Cham",
	"Cher": "Cherokee",
	"Chrs": "Chorasmian",
	"Copt": "Coptic",
	"Qaac": "Coptic",
	"Cpmn": "Cypro_Minoan",
	"Cprt": "Cypriot",
	"Cyrl": "Cyrillic",
	"Deva": "Devanagari",
	"Diak": "Dives_Akuru",
	"Dogr": "Dogra",
	"Dsrt": "Deseret",
	"Dupl": "Duployan",
	"Egyp": "Egyptian_Hieroglyphs",
	"Elba": "Elbasan",
	"Elym": "Elymaic",
	"Ethi": "Ethiopic",
	"Geor": "Georgian",
	"Glag": "Glagolitic",
	"Gong": "Gunjala_Gondi",
	"Gonm": "Masaram_Gondi",
	"Goth": "Gothic",
	"Gran": "Grantha",
	"Grek": "Greek",
	"Gujr": "Gujarati",
	"Guru": "Gurmukhi",
	"Hang": "Hangul",
	"Hani": "Han",
	"Hano": "Hanunoo",
	"Hatr": "Hatran",
	"Hebr": "Hebrew",
	"Hira": "Hiragana",
	"Hluw": "Anatolian_Hieroglyphs",
	"Hmng": "Pahawh_Hmong",
	"Hmnp": "Nyiakeng_Puachue_Hmong",
	"Hung": "Old_Hungarian",
	"Ital": "Old_Italic",
	"Java": "Javanese",
	"Kali": "Kayah_Li",
	"Kana": "Katakana",
	"Kawi": "Kawi",
	"Khar": "Kharoshthi",
	"Khmr": "Khmer",
	"Khoj": "Khojki",
	"Kits": "Khitan_Small_Script",
	"Knda": "Kannada",
	"Kthi": "Kaithi",
	"Lana": "Tai_Tham",
	"Laoo": "Lao",
	"Latn": "Latin",
	"Lepc": "Lepcha",
	"Limb": "Limbu",
	"Lina": "Linear_A",
	"Linb": "Linear_B",
	"Lisu": "Lisu",
	"Lyci": "Lycian",
	"Lydi": "Lydian",
	"Mahj": "Mahajani",
	"Maka": "Makasar",
	"Mand": "Mandaic",
	"Mani": "Manichaean",
	"Marc": "Marchen",
	"Medf": "Medefaidrin",
	"Mend": "Mende_Kikakui",
	"Merc": "Meroitic_Cursive",
	"Mero": "Meroitic_Hieroglyphs",
	"Mlym": "Malayalam",
	"Modi": "Modi",
	"Mong": "Mongolian",
	"Mroo": "Mro",
	"Mtei": "Meetei_Mayek",
	"Mult": "Multani",
	"Mymr": "Myanmar",
	"Nagm": "Nag_Mundari",
	"Nand": "Nandinagari",
	"Narb": "Old_North_Arabian",
	"Nbat": "Nabataean",
	"Newa": "Newa",
	"Nkoo": "Nko",
	"Nshu": "Nushu",
	"Ogam": "Ogham",
	"Olck": "Ol_Chiki",
	"Orkh": "Old_Turkic",
	"Orya": "Oriya",
	"Osge": "Osage",
	"Osma": "Osmanya",
	"Ougr": "Old_Uyghur",
	"Palm": "Palmyrene",
	"Pauc": "Pau_Cin_Hau",
	"Perm": "Old_Permic",
	"Phag": "Phags_Pa",
	"Phli": "Inscriptional_Pahlavi",
	"Phlp": "Psalter_Pahlavi",
	"Phnx": "Phoenician",
	"Plrd": "Miao",
	"Prti": "Inscriptional_Parthian",
	"Rjng": "Rejang",
	"Rohg": "Hanifi_Rohingya",
	"Runr": "Runic",
	"Samr": "Samaritan",
	"Sarb": "Old_South_Arabian",
	"Saur": "Saurashtra",
	"Sgnw": "SignWriting",
	"Shaw": "Shavian",
	"Shrd": "Sharada",
	"Sidd": "Siddham",
	"Sind": "Khudawadi",
	"Sinh": "Sinhala",
	"Sogd": "Sogdian",
	"Sogo": "Old_Sogdian",
	"Sora": "Sora_Sompeng",
	"Soyo": "Soyombo",
	"Sund": "Sundanese",
	"Sylo": "Syloti_Nagri",
	"Syrc": "Syriac",
	"Tagb": "Tagbanwa",
	"Takr": "Takri",
	"Tale": "Tai_Le",
	"Talu": "New_Tai_Lue",
	"Taml": "Tamil",
	"Tang": "Tangut",
	"Tavt": "Tai_Viet",
	"Telu": "Telugu",
	"Tfng": "Tifinagh",
	"Tglg": "Tagalog",
	"Thaa": "Thaana",
	"Thai": "Thai",
	"Tibt": "Tibetan",
	"Tirh": "Tirhuta",
	"Tnsa": "Tangsa",
	"Toto": "Toto",
	"Ugar": "Ugaritic",
	"Vaii": "Vai",
	"Vith": "Vithkuqi",
	"Wara": "Warang_Citi",
	"Wcho": "Wancho",
	"Xpeo": "Old_Persian",
	"Xsux": "Cuneiform",
	"Yezi": "Yezidi",
	"Yiii": "Yi",
	"Zanb": "Zanabazar_Square",
	"Zinh": "Inherited",
	"Qaai": "Inherited",
	"Zyyy": "Common",
}

var binaryPropertyAliases = map[string]string{
	"AHex":    "ASCII_Hex_Digit",
	"Alpha":   "Alphabetic",
	"Bidi_C":  "Bidi_Control",
	"Dep":     "Deprecated",
	"Dia":     "Diacritic",
	"DI":      "Default_Ignorable_Code_Point",
	"Ext":     "Extender",
	"Gr_Base": "Grapheme_Base",
	"Gr_Ext":  "Grapheme_Extend",
	"Hex":     "Hex_Digit",
	"IDC":     "ID_Continue",
	"IDS":     "ID_Start",
	"IDSB":    "IDS_Binary_Operator",
	"IDST":    "IDS_Trinary_Operator",
	"Ideo":    "Ideographic",
	"Join_C":  "Join_Control",
	"LOE":     "Logical_Order_Exception",
	"Lower":   "Lowercase",
	"NChar":   "Noncharacter_Code_Point",
	"Pat_Syn": "Pattern_Syntax",
	"Pat_WS":  "Pattern_White_Space",
	"QMark":   "Quotation_Mark",
	"RI":      "Regional_Indicator",
	"SD":      "Soft_Dotted",
	"STerm":   "Sentence_Terminal",
	"Term":    "Terminal_Punctuation",
	"UIdeo":   "Unified_Ideograph",
	"Upper":   "Uppercase",
	"VS":      "Variation_Selector",
	"WSpace":  "White_Space",
	"space":   "White_Space",
	"XIDC":    "XID_Continue",
	"XIDS":    "XID_Start",
}

func lookupGeneralCategory(val string) (func(uint32) bool, bool) {
	if rt, ok := generalCategoryAliases[val]; ok {
		return func(cp uint32) bool { return unicode.Is(rt, rune(cp)) }, true
	}
	return nil, false
}

func lookupScript(val string) (func(uint32) bool, bool) {
	if alias, ok := scriptAliases[val]; ok {
		val = alias
	}
	if rt, ok := unicode.Scripts[val]; ok {
		return func(cp uint32) bool { return unicode.Is(rt, rune(cp)) }, true
	}
	return nil, false
}

func lookupBinaryProperty(name string) (func(uint32) bool, bool) {
	if alias, ok := binaryPropertyAliases[name]; ok {
		name = alias
	}
	switch name {
	case "Any":
		return func(cp uint32) bool { return cp <= 0x10FFFF }, true
	case "ASCII":
		return func(cp uint32) bool { return cp <= 0x7F }, true
	case "Assigned":
		return func(cp uint32) bool { return cp <= 0x10FFFF && !unicode.Is(unicode.Cn, rune(cp)) }, true
	case "Alphabetic":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.IsOneOf([]*unicode.RangeTable{unicode.L, unicode.Nl, unicode.Other_Alphabetic}, r)
		}, true
	case "Uppercase":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.Is(unicode.Lu, r) || unicode.Is(unicode.Other_Uppercase, r)
		}, true
	case "Lowercase":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.Is(unicode.Ll, r) || unicode.Is(unicode.Other_Lowercase, r)
		}, true
	case "Cased":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.IsOneOf([]*unicode.RangeTable{unicode.LC, unicode.Other_Uppercase, unicode.Other_Lowercase}, r)
		}, true
	case "Math":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.Is(unicode.Sm, r) || unicode.Is(unicode.Other_Math, r)
		}, true
	case "ID_Start", "XID_Start":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.IsOneOf([]*unicode.RangeTable{unicode.L, unicode.Nl, unicode.Other_ID_Start}, r) &&
				!unicode.IsOneOf([]*unicode.RangeTable{unicode.Pattern_Syntax, unicode.Pattern_White_Space}, r)
		}, true
	case "ID_Continue", "XID_Continue":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.IsOneOf([]*unicode.RangeTable{unicode.L, unicode.Nl, unicode.Other_ID_Start, unicode.Mn, unicode.Mc, unicode.Nd, unicode.Pc, unicode.Other_ID_Continue}, r) &&
				!unicode.IsOneOf([]*unicode.RangeTable{unicode.Pattern_Syntax, unicode.Pattern_White_Space}, r)
		}, true
	case "Default_Ignorable_Code_Point":
		return func(cp uint32) bool {
			r := rune(cp)
			if unicode.Is(unicode.White_Space, r) || unicode.Is(unicode.Prepended_Concatenation_Mark, r) {
				return false
			}
			if cp >= 0xFFF9 && cp <= 0xFFFB {
				return false
			}
			return unicode.IsOneOf([]*unicode.RangeTable{unicode.Other_Default_Ignorable_Code_Point, unicode.Cf, unicode.Variation_Selector}, r)
		}, true
	case "Grapheme_Extend":
		return func(cp uint32) bool {
			r := rune(cp)
			return unicode.IsOneOf([]*unicode.RangeTable{unicode.Me, unicode.Mn, unicode.Other_Grapheme_Extend}, r)
		}, true
	case "Grapheme_Base":
		return func(cp uint32) bool {
			r := rune(cp)
			return !unicode.IsOneOf([]*unicode.RangeTable{unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Cn, unicode.Zl, unicode.Zp, unicode.Me, unicode.Mn, unicode.Other_Grapheme_Extend}, r)
		}, true
	}
	if rt, ok := unicode.Properties[name]; ok {
		return func(cp uint32) bool { return unicode.Is(rt, rune(cp)) }, true
	}
	return nil, false
}

// LookupUnicodeProperty resolves an ES262 \p{expr} or \P{expr} expression.
func LookupUnicodeProperty(expr string, invert bool) (UnicodePropMatcher, bool) {
	if expr == "" {
		return UnicodePropMatcher{}, false
	}
	if eq := strings.IndexByte(expr, '='); eq >= 0 {
		propName := expr[:eq]
		propVal := expr[eq+1:]
		if propVal == "" {
			return UnicodePropMatcher{}, false
		}
		switch propName {
		case "General_Category", "gc":
			if pred, ok := lookupGeneralCategory(propVal); ok {
				return UnicodePropMatcher{Name: expr, Invert: invert, pred: pred}, true
			}
		case "Script", "sc", "Script_Extensions", "scx":
			if pred, ok := lookupScript(propVal); ok {
				return UnicodePropMatcher{Name: expr, Invert: invert, pred: pred}, true
			}
		}
		return UnicodePropMatcher{}, false
	}
	if pred, ok := lookupBinaryProperty(expr); ok {
		return UnicodePropMatcher{Name: expr, Invert: invert, pred: pred}, true
	}
	if pred, ok := lookupGeneralCategory(expr); ok {
		return UnicodePropMatcher{Name: expr, Invert: invert, pred: pred}, true
	}
	return UnicodePropMatcher{}, false
}
