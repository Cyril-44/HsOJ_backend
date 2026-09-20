package problem

import (
	"strings"
)

// Language versions available for submissions.  Each entry pairs a stable
// language slug (the judge worker's executor) with a human version label;
// submissions reference "lang/version" ("cpp/11", "java/8", "pascal/fpc"),
// and problems pin the exact set they accept (TopCoder-class problems list
// every version they support; traditional problems keep their legacy slugs).
type LanguageVersion struct {
	Language string `json:"language"` // cpp | java | pascal | python | go | c
	Version  string `json:"version"`  // 11 | 17 | 20 | 23 | 8 | 11 | 17 | 21 | 25 | fpc | 3 | ...
	// DisplayName is the两级选择器的第二级文案 ("C++ 11").
	DisplayName string `json:"displayName"`
}

var languageVersions = []LanguageVersion{
	{Language: "cpp", Version: "11", DisplayName: "C++ 11"},
	{Language: "cpp", Version: "14", DisplayName: "C++ 14"},
	{Language: "cpp", Version: "17", DisplayName: "C++ 17"},
	{Language: "cpp", Version: "20", DisplayName: "C++ 20"},
	{Language: "cpp", Version: "23", DisplayName: "C++ 23"},
	{Language: "java", Version: "8", DisplayName: "Java 8"},
	{Language: "java", Version: "11", DisplayName: "Java 11"},
	{Language: "java", Version: "17", DisplayName: "Java 17"},
	{Language: "java", Version: "21", DisplayName: "Java 21"},
	{Language: "java", Version: "25", DisplayName: "Java 25"},
	{Language: "pascal", Version: "fpc", DisplayName: "Free Pascal"},
	{Language: "python", Version: "3", DisplayName: "Python 3"},
	{Language: "go", Version: "", DisplayName: "Go"},
	{Language: "c", Version: "", DisplayName: "C"},
}

var languagesBySlug = func() map[string][]LanguageVersion {
	m := map[string][]LanguageVersion{}
	for _, v := range languageVersions {
		m[v.Language] = append(m[v.Language], v)
	}
	return m
}()

// LanguageVersions returns the two-level selector model: languages in
// stable order with their available versions.
func LanguageVersions() []LanguageVersion {
	out := append([]LanguageVersion(nil), languageVersions...)
	return out
}

// ValidLanguageRef reports whether "lang" or "lang/version" names a
// known executor.
func ValidLanguageRef(ref string) bool {
	_, _, ok := SplitLanguageRef(ref)
	return ok
}

// SplitLanguageRef parses "cpp/11" into ("cpp", "11"); bare "go" maps to
// ("go", "").
func SplitLanguageRef(ref string) (language, version string, ok bool) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		language, version = ref[:i], ref[i+1:]
	} else {
		language = ref
	}
	for _, v := range languageVersions {
		if v.Language == language && v.Version == version {
			return language, version, true
		}
	}
	return "", "", false
}

// problemLanguages is the per-problem allow-list (Problem.AllowedLanguages;
// nil/empty keeps the legacy default set).
func validProblemLanguage(ref string, allowed []string) bool {
	language, version, ok := SplitLanguageRef(ref)
	if !ok {
		return false
	}
	if len(allowed) == 0 {
		// Legacy default: the pre-TopCoder slugs only.
		switch language {
		case "python", "go", "cpp":
			return version == "" || language == "cpp" && version == "17" || language == "python" && version == "3"
		default:
			return version == ""
		}
	}
	for _, entry := range allowed {
		l, v, ok := SplitLanguageRef(entry)
		if ok && l == language && v == version {
			return true
		}
	}
	return false
}

// WireLanguageVersion extracts the version part of "cpp/11" ("11"); bare
// slugs map to their historical version tags.
func WireLanguageVersion(ref string) string {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		return ref[i+1:]
	}
	switch ref {
	case "cpp17":
		return "17"
	case "python3":
		return "3"
	default:
		return ""
	}
}

// TopCoderLanguageSet is the allow-list the importer pins on every
// TopCoder-class problem (C++ 11-23, Java 8-25, Free Pascal).
func TopCoderLanguageSet() []string {
	return []string{
		"cpp/11", "cpp/14", "cpp/17", "cpp/20", "cpp/23",
		"java/8", "java/11", "java/17", "java/21", "java/25",
		"pascal/fpc",
	}
}
