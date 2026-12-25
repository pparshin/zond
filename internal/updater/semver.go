package updater

import (
	"fmt"
	"strconv"
	"strings"
)

// SemVer represents a parsed Semantic Version (MAJOR.MINOR.PATCH[-PRERELEASE]).
type SemVer struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

// ParseSemVer parses a semantic version string with an optional leading "v" or "V"
// and optional "+build" metadata. Returns ok=false for non-SemVer strings such as "dev".
func ParseSemVer(raw string) (SemVer, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SemVer{}, false
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = s[1:]
	}
	if s == "" {
		return SemVer{}, false
	}

	// Strip optional build metadata (+...).
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}

	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
		if pre == "" {
			return SemVer{}, false
		}
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return SemVer{}, false
	}

	nums := make([]int, 3)
	for i, p := range parts {
		if p == "" {
			return SemVer{}, false
		}
		// Reject leading zeros on multi-digit numeric identifiers per SemVer 2.0.0.
		if len(p) > 1 && p[0] == '0' {
			return SemVer{}, false
		}
		for j := range len(p) {
			if p[j] < '0' || p[j] > '9' {
				return SemVer{}, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return SemVer{}, false
		}
		nums[i] = n
	}

	return SemVer{
		Major:      nums[0],
		Minor:      nums[1],
		Patch:      nums[2],
		Prerelease: pre,
	}, true
}

// IsStable reports whether v has no prerelease identifier.
func (v SemVer) IsStable() bool {
	return v.Prerelease == ""
}

// String returns the canonical "vMAJOR.MINOR.PATCH[-PRERELEASE]" representation.
func (v SemVer) String() string {
	if v.Prerelease != "" {
		return fmt.Sprintf("v%d.%d.%d-%s", v.Major, v.Minor, v.Patch, v.Prerelease)
	}
	return fmt.Sprintf("v%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// CoreString returns "MAJOR.MINOR.PATCH" without the leading "v" or prerelease suffix.
func (v SemVer) CoreString() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// CompareSemVer compares two semantic versions according to SemVer 2.0.0 precedence rules.
// Returns -1 if a < b, 0 if a == b, and +1 if a > b.
func CompareSemVer(a, b SemVer) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	// A stable release has higher precedence than a prerelease of the same core version.
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	return comparePrerelease(a.Prerelease, b.Prerelease)
}

func comparePrerelease(a, b string) int {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	n := min(len(aParts), len(bParts))
	for i := range n {
		ap, bp := aParts[i], bParts[i]
		if ap == bp {
			continue
		}
		aNum, aIsNum := parseUint(ap)
		bNum, bIsNum := parseUint(bp)
		switch {
		case aIsNum && bIsNum:
			if aNum < bNum {
				return -1
			}
			return 1
		case aIsNum:
			// Numeric identifiers always have lower precedence than non-numeric identifiers.
			return -1
		case bIsNum:
			return 1
		default:
			return strings.Compare(ap, bp)
		}
	}
	return cmpInt(len(aParts), len(bParts))
}

func parseUint(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
