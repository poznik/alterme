package manifest

import (
	"fmt"
	"strconv"
	"strings"
)

// Semver represents a parsed semantic version (major.minor.patch[-prerelease]).
type Semver struct {
	Major int
	Minor int
	Patch int
	Pre   string
}

// ParseSemver parses a module version string matching manifest.schema.json.
func ParseSemver(s string) (Semver, error) {
	core, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Semver{}, fmt.Errorf("manifest: invalid semver %q", s)
	}
	maj, err := parseUintPart(parts[0])
	if err != nil {
		return Semver{}, fmt.Errorf("manifest: invalid semver %q: %w", s, err)
	}
	min, err := parseUintPart(parts[1])
	if err != nil {
		return Semver{}, fmt.Errorf("manifest: invalid semver %q: %w", s, err)
	}
	pat, err := parseUintPart(parts[2])
	if err != nil {
		return Semver{}, fmt.Errorf("manifest: invalid semver %q: %w", s, err)
	}
	return Semver{Major: maj, Minor: min, Patch: pat, Pre: pre}, nil
}

func parseUintPart(s string) (int, error) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, fmt.Errorf("bad number %q", s)
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("bad number %q", s)
	}
	return v, nil
}

// CompareSemver returns -1 if a < b, 0 if a == b, +1 if a > b.
func CompareSemver(a, b string) (int, error) {
	sa, err := ParseSemver(a)
	if err != nil {
		return 0, err
	}
	sb, err := ParseSemver(b)
	if err != nil {
		return 0, err
	}
	switch {
	case sa.Major != sb.Major:
		return cmpInt(sa.Major, sb.Major), nil
	case sa.Minor != sb.Minor:
		return cmpInt(sa.Minor, sb.Minor), nil
	case sa.Patch != sb.Patch:
		return cmpInt(sa.Patch, sb.Patch), nil
	case sa.Pre == sb.Pre:
		return 0, nil
	case sa.Pre == "":
		return 1, nil
	case sb.Pre == "":
		return -1, nil
	default:
		return comparePre(sa.Pre, sb.Pre), nil
	}
}

// MajorVersion returns the major version number of a semver string.
func MajorVersion(s string) (int, error) {
	sv, err := ParseSemver(s)
	if err != nil {
		return 0, err
	}
	return sv.Major, nil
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

func comparePre(a, b string) int {
	ap := strings.Split(a, ".")
	bp := strings.Split(b, ".")
	n := len(ap)
	if len(bp) < n {
		n = len(bp)
	}
	for i := range n {
		if ap[i] == bp[i] {
			continue
		}
		ai, aerr := strconv.Atoi(ap[i])
		bi, berr := strconv.Atoi(bp[i])
		switch {
		case aerr == nil && berr == nil:
			return cmpInt(ai, bi)
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		case ap[i] < bp[i]:
			return -1
		default:
			return 1
		}
	}
	return cmpInt(len(ap), len(bp))
}
