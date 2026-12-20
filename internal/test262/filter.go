package test262

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Skip-reason categories. Every skipped test is attributed to exactly one
// reason, and reasons are grouped by category so the baseline report can
// explain *why* a slice of the corpus was not executed.
const (
	SkipCategoryPath    = "path"
	SkipCategoryFlag    = "flag"
	SkipCategoryFeature = "feature"
	SkipCategorySyntax  = "syntax"
	SkipCategoryPhase   = "phase"
)

// SkipPathPrefixes is the explicit cut-list of Test262 subtrees that are out of
// scope for libcm in this phase (Annex B legacy semantics, host Intl, staging
// proposals, and the concurrency/GC-dependent built-ins).
var SkipPathPrefixes = []string{
	"test/annexB/",
	"test/intl402/",
	"test/staging/",
	"test/built-ins/Atomics/",
	"test/built-ins/SharedArrayBuffer/",
	"test/built-ins/Temporal/",
	"test/built-ins/FinalizationRegistry/",
	"test/built-ins/ShadowRealm/",
}

// SkipFlags are Test262 flags that put a test outside this harness's execution
// model.
var SkipFlags = []string{
	"noStrict",
	"raw",
	"CanBlockIsFalse",
	"CanBlockIsTrue",
	"non-deterministic",
}

// skipFeaturesExact is the explicit feature cut-list: features libcm does not
// implement (or cannot implement deterministically in a bounded arena).
var skipFeaturesExact = map[string]struct{}{
	"SharedArrayBuffer":               {},
	"decorators":                      {},
	"explicit-resource-management":    {},
	"source-phase-imports":            {},
	"import-attributes":               {},
	"import-assertions":               {},
	"json-modules":                    {},
	"regexp-lookbehind":               {},
	"regexp-named-groups":             {},
	"regexp-unicode-property-escapes": {},
	"regexp-v-flag":                   {},
	"regexp-match-indices":            {},
	"regexp-duplicate-named-groups":   {},
	"tail-call-optimization":          {},
	"shadow-realm":                    {},
	"ShadowRealm":                     {},
	"caller":                          {},
	"legacy-regexp":                   {},
	"hashbang":                        {},
	"FinalizationRegistry":            {},
	"host-gc-required":                {},
	"IsHTMLDDA":                       {},
	"cross-realm":                     {},
}

// skipFeaturePrefixes catches whole families (`Intl.DateTimeFormat`, `Atomics.wait`,
// `Temporal.Duration`, ...) that would otherwise need a per-specifier entry.
var skipFeaturePrefixes = []string{"Intl", "Atomics", "Temporal"}

// Audited untagged Phase 1D/2A fixtures, keyed by path and exact body hash.
// Unknown revisions execute rather than being silently excluded.
var untaggedFeatureBodies = map[string]struct{ hash, reason string }{
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-digit-class-escape-negative-cases.js":          {"6471c3f37e153493eca5cd021e4a82f1e9611cbe3bccb8431d7c2aa1cd072c90", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-digit-class-escape-positive-cases.js":          {"6d731f2a1d7af2fc04bc22bb36228fa88a6c0b3004dded8af64aa82949d5171d", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-non-digit-class-escape-negative-cases.js":      {"dd6bdf5d5986ae2e046dcf83a70eaa5a6b95e6892da7d394b2b27b504833f1b7", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-non-digit-class-escape-positive-cases.js":      {"734a0e0733bb9726d59f0b36e0acf5b19675e834b37def1b788ab76803bcfd39", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-non-whitespace-class-escape-negative-cases.js": {"0bf5db7e56a65b7a673694b96f7c8559b532fd3ec09a30f65bd5d1160cdaa3f9", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-non-whitespace-class-escape-positive-cases.js": {"efef08924f205e6da150e5c8213c07c90e662a2a03d534b41f821ebeceb59cbb", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-non-word-class-escape-negative-cases.js":       {"ea2975c42fc7c1d4a02834f4501a8c38f245cf3aa18d3d7883303b56440bd49c", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-non-word-class-escape-positive-cases.js":       {"975ef6bf3c8176acfdf071023c6f2703db339e08c488b885c1293d813b706b03", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-whitespace-class-escape-negative-cases.js":     {"63625bed11c0d047241b475ce56a4f08e3694a23d1bf3e605f7abbd06ecf48da", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-whitespace-class-escape-positive-cases.js":     {"b1819aa211b511dc8872cd1f5c893c0ddbe80913436d47c9be5f963338e080d9", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-word-class-escape-negative-cases.js":           {"9f775d6c85ab4dbbb41dd52406f4f220e9096ce5672fa125505d990a33c50fac", "feature:regexp-v-flag-untagged"},
	"test/built-ins/RegExp/CharacterClassEscapes/character-class-word-class-escape-positive-cases.js":           {"64d93d21c2527616372388de2d4a8a1136e2eded7fed460239160dd3ab960a0e", "feature:regexp-v-flag-untagged"},
	"test/language/import/import-defer/syntax/import-attributes.js":                                             {"54d5ffd55887b56b92ebee967fefe9379d7ae76d17107797ee1883234c55d039", "feature:import-attributes-untagged"},
}

// ClassifyPath reports whether a test path is excluded by the path cut-list.
func ClassifyPath(relPath string) (reason string, skip bool) {
	for _, prefix := range SkipPathPrefixes {
		if strings.HasPrefix(relPath, prefix) {
			return "path:" + prefix, true
		}
	}
	return "", false
}

// ClassifyTest decides whether a test must be skipped before execution.
//
// The checks run in a fixed order so skip accounting is deterministic:
// path cut-list, flag cut-list, feature cut-list, audited untagged features. The first match wins and is reported as "<category>:<detail>".
func ClassifyTest(relPath string, fm Frontmatter, body string) (reason string, skip bool) {
	if r, ok := ClassifyPath(relPath); ok {
		return r, true
	}
	for _, flag := range SkipFlags {
		if fm.HasFlag(flag) {
			return "flag:" + flag, true
		}
	}
	for _, feature := range fm.Features {
		if isCutFeature(feature) {
			return "feature:" + feature, true
		}
	}
	if entry, ok := untaggedFeatureBodies[relPath]; ok && fmt.Sprintf("%x", sha256.Sum256([]byte(body))) == entry.hash {
		return entry.reason, true
	}
	return "", false
}

func isCutFeature(feature string) bool {
	if _, ok := skipFeaturesExact[feature]; ok {
		return true
	}
	for _, prefix := range skipFeaturePrefixes {
		if strings.HasPrefix(feature, prefix) {
			return true
		}
	}
	return false
}

// CategoryOf maps a root-relative test path to its top-level category
// (`language`, `built-ins`, `annexB`, `intl402`, ...).
func CategoryOf(relPath string) string {
	parts := strings.Split(relPath, "/")
	if len(parts) >= 2 && parts[0] == "test" {
		return parts[1]
	}
	if len(parts) > 0 {
		return parts[0]
	}
	return "unknown"
}

func reasonCategory(reason string) string {
	if idx := strings.IndexByte(reason, ':'); idx > 0 {
		return reason[:idx]
	}
	return "other"
}

func reasonLabel(reason string) string {
	if idx := strings.IndexByte(reason, ':'); idx > 0 {
		return reason[idx+1:]
	}
	return reason
}

// formatReason renders a skip reason for the human-readable report.
func formatReason(reason string) string {
	return fmt.Sprintf("%-7s %s", reasonCategory(reason), reasonLabel(reason))
}
