package test262

import (
	"fmt"
	"regexp"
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
}

// SkipFlags are Test262 flags that put a test outside this harness's execution
// model. `module` is skipped because libcm's ES module support requires a
// host-supplied ModuleResolver; wiring one cleanly for arbitrary relative
// imports is deferred, so module tests are counted separately in the report
// (see the `flag:module` skip reason) instead of being silently dropped.
var SkipFlags = []string{
	"noStrict",
	"raw",
	"CanBlockIsFalse",
	"CanBlockIsTrue",
	"non-deterministic",
	"module",
}

// skipFeaturesExact is the explicit feature cut-list: features libcm does not
// implement (or cannot implement deterministically in a bounded arena).
var skipFeaturesExact = map[string]struct{}{
	"SharedArrayBuffer":               {},
	"Float16Array":                    {},
	"ResizableArrayBuffer":            {},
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

// syntaxCutList is the fail-closed source cut-list: libcm rejects these
// constructs with ErrUnsupportedSyntax, so any test mentioning them can never
// pass and is skipped up front.
var syntaxCutList = []struct {
	reason string
	re     *regexp.Regexp
}{
	{"eval(", regexp.MustCompile(`\beval\s*\(`)},
	{"new Function(", regexp.MustCompile(`\bnew\s+Function\s*\(`)},
	{"with (", regexp.MustCompile(`\bwith\s*\(`)},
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
// path cut-list, flag cut-list, negative phase, feature cut-list, source
// cut-list. The first match wins and is reported as "<category>:<detail>".
func ClassifyTest(relPath string, fm Frontmatter, body string) (reason string, skip bool) {
	if r, ok := ClassifyPath(relPath); ok {
		return r, true
	}
	for _, flag := range SkipFlags {
		if fm.HasFlag(flag) {
			return "flag:" + flag, true
		}
	}
	if fm.Negative != nil && fm.Negative.Phase == "resolution" {
		// Resolution-phase negatives require module linking, which the module
		// flag already excludes; keep the reason explicit in case a stray test
		// omits the flag.
		return "phase:resolution", true
	}
	for _, feature := range fm.Features {
		if isCutFeature(feature) {
			return "feature:" + feature, true
		}
	}
	for _, cut := range syntaxCutList {
		if cut.re.MatchString(body) {
			return "syntax:" + cut.reason, true
		}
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
