package pluginmgr

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PlatformAPIVersion is the P1 platform server API version used to evaluate
// manifest serverApi ranges (major version 1).
const PlatformAPIVersion = "1"

const platformAPISemver = "1.0.0"

// Semver is a small semantic-version value (major.minor.patch with optional
// prerelease/build metadata). Build metadata is ignored for ordering.
type Semver struct {
	Major uint64
	Minor uint64
	Patch uint64
	Pre   []string
	Build []string
}

func (v Semver) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Pre) > 0 {
		s += "-" + strings.Join(v.Pre, ".")
	}
	if len(v.Build) > 0 {
		s += "+" + strings.Join(v.Build, ".")
	}
	return s
}

// ParseSemver parses a strict semantic version (exactly three numeric
// components, valid prerelease/build identifiers, no leading zeros).
func ParseSemver(s string) (Semver, error) {
	if s == "" || strings.TrimSpace(s) != s {
		return Semver{}, errors.New("semantic version is empty or has surrounding whitespace")
	}
	core := s
	var build, pre string
	if i := strings.IndexByte(core, '+'); i >= 0 {
		build = core[i+1:]
		core = core[:i]
		if build == "" {
			return Semver{}, errors.New("semantic version has empty build metadata")
		}
		if err := validateDotIdentifiers(build, true); err != nil {
			return Semver{}, err
		}
	}
	if i := strings.IndexByte(core, '-'); i >= 0 {
		pre = core[i+1:]
		core = core[:i]
		if pre == "" {
			return Semver{}, errors.New("semantic version has empty prerelease")
		}
		if err := validateDotIdentifiers(pre, false); err != nil {
			return Semver{}, err
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Semver{}, errors.New("semantic version must have major.minor.patch")
	}
	nums := make([]uint64, 3)
	for i, p := range parts {
		n, err := parseSemverNumber(p)
		if err != nil {
			return Semver{}, err
		}
		nums[i] = n
	}
	v := Semver{Major: nums[0], Minor: nums[1], Patch: nums[2]}
	if pre != "" {
		v.Pre = strings.Split(pre, ".")
	}
	if build != "" {
		v.Build = strings.Split(build, ".")
	}
	return v, nil
}

func parseSemverNumber(s string) (uint64, error) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, errors.New("semantic version numeric component is invalid")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("semantic version numeric component is invalid")
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, errors.New("semantic version numeric component overflows")
	}
	return n, nil
}

func validateDotIdentifiers(s string, build bool) error {
	for _, id := range strings.Split(s, ".") {
		if id == "" {
			return errors.New("semantic version identifier is empty")
		}
		numeric := true
		for i := 0; i < len(id); i++ {
			c := id[i]
			if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-' {
				if c < '0' || c > '9' {
					numeric = false
				}
				continue
			}
			return errors.New("semantic version identifier has invalid characters")
		}
		if !build && numeric && len(id) > 1 && id[0] == '0' {
			return errors.New("numeric prerelease identifier must not have leading zeros")
		}
	}
	return nil
}

// CompareSemver compares precedence of a and b (-1, 0, +1). Build metadata is
// ignored. Prerelease versions sort before the corresponding release.
func CompareSemver(a, b Semver) int {
	if c := cmpUint(a.Major, b.Major); c != 0 {
		return c
	}
	if c := cmpUint(a.Minor, b.Minor); c != 0 {
		return c
	}
	if c := cmpUint(a.Patch, b.Patch); c != 0 {
		return c
	}
	if len(a.Pre) == 0 && len(b.Pre) == 0 {
		return 0
	}
	if len(a.Pre) == 0 {
		return 1
	}
	if len(b.Pre) == 0 {
		return -1
	}
	for i := 0; i < len(a.Pre) && i < len(b.Pre); i++ {
		x, y := a.Pre[i], b.Pre[i]
		if x == y {
			continue
		}
		xn, xerr := strconv.ParseUint(x, 10, 64)
		yn, yerr := strconv.ParseUint(y, 10, 64)
		switch {
		case xerr == nil && yerr == nil:
			return cmpUint(xn, yn)
		case xerr == nil:
			return -1
		case yerr == nil:
			return 1
		default:
			if x < y {
				return -1
			}
			return 1
		}
	}
	return cmpInt(len(a.Pre), len(b.Pre))
}

func cmpUint(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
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

// partialVersion is a range operand which may omit (or wildcard) minor/patch.
type partialVersion struct {
	major    uint64
	minor    uint64
	patch    uint64
	hasMinor bool
	hasPatch bool
	pre      []string
}

func parsePartialVersion(s string) (partialVersion, error) {
	if s == "" || strings.TrimSpace(s) != s {
		return partialVersion{}, errors.New("version range operand is empty")
	}
	if s == "*" || s == "x" || s == "X" {
		return partialVersion{}, nil
	}
	core := s
	pre := ""
	if i := strings.IndexByte(core, '+'); i >= 0 {
		// Build metadata is syntactically checked but irrelevant to range matching.
		if err := validateDotIdentifiers(core[i+1:], true); err != nil {
			return partialVersion{}, err
		}
		core = core[:i]
	}
	if i := strings.IndexByte(core, '-'); i >= 0 {
		pre = core[i+1:]
		core = core[:i]
		if err := validateDotIdentifiers(pre, false); err != nil {
			return partialVersion{}, err
		}
		// A prerelease requires a full version.
		if strings.Count(core, ".") != 2 {
			return partialVersion{}, errors.New("prerelease requires a full major.minor.patch version")
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return partialVersion{}, errors.New("version range operand has too many components")
	}
	var p partialVersion
	wildcard := false
	for i, part := range parts {
		if part == "*" || part == "x" || part == "X" {
			if i == 0 {
				// Only a bare "*" is allowed as all-wildcard; handled above.
				return partialVersion{}, errors.New("invalid wildcard in version range")
			}
			wildcard = true
			continue
		}
		if wildcard {
			return partialVersion{}, errors.New("version component after wildcard")
		}
		n, err := parseSemverNumber(part)
		if err != nil {
			return partialVersion{}, err
		}
		switch i {
		case 0:
			p.major = n
		case 1:
			p.minor = n
			p.hasMinor = true
		case 2:
			p.patch = n
			p.hasPatch = true
		}
	}
	if len(parts) >= 2 && p.hasMinor {
		// fine
	}
	if len(parts) >= 3 && p.hasPatch {
		// fine
	}
	if pre != "" {
		p.pre = strings.Split(pre, ".")
		// pre requires all components present (validated above).
		p.hasMinor = true
		p.hasPatch = true
	}
	return p, nil
}

func (p partialVersion) full() Semver {
	return Semver{Major: p.major, Minor: p.minor, Patch: p.patch, Pre: append([]string(nil), p.pre...)}
}

func (p partialVersion) complete() bool { return p.hasMinor && p.hasPatch }

func (p partialVersion) nextUpper() Semver {
	if !p.hasMinor {
		return Semver{Major: p.major + 1}
	}
	if !p.hasPatch {
		return Semver{Major: p.major, Minor: p.minor + 1}
	}
	return Semver{Major: p.major, Minor: p.minor, Patch: p.patch + 1}
}

type rangePredicate func(Semver) bool

type versionRange struct {
	orGroups [][]rangePredicate
}

func (r *versionRange) contains(v Semver) bool {
	for _, group := range r.orGroups {
		ok := true
		for _, p := range group {
			if !p(v) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// ParseVersionRange parses a semver comparator range supporting:
// comparators >=, >, <=, <, =, ^, ~; bare versions / partial X-ranges;
// whitespace/comma for AND and "||" for OR. Example: ">=1 <2".
func ParseVersionRange(expr string) (*versionRange, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, errors.New("version range is empty")
	}
	orParts := strings.Split(expr, "||")
	result := &versionRange{}
	for _, orPart := range orParts {
		if strings.TrimSpace(orPart) == "" {
			return nil, errors.New("version range has an empty alternative")
		}
		normalized := strings.ReplaceAll(orPart, ",", " ")
		fields := strings.Fields(normalized)
		if len(fields) == 0 {
			return nil, errors.New("version range has an empty alternative")
		}
		// Allow a separated operator: ">= 1 < 2".
		joined := make([]string, 0, len(fields))
		for i := 0; i < len(fields); i++ {
			f := fields[i]
			if isOperatorOnly(f) {
				if i+1 >= len(fields) {
					return nil, errors.New("version range operator has no operand")
				}
				joined = append(joined, f+fields[i+1])
				i++
				continue
			}
			joined = append(joined, f)
		}
		group := make([]rangePredicate, 0, len(joined))
		for _, token := range joined {
			preds, err := parseRangeToken(token)
			if err != nil {
				return nil, err
			}
			group = append(group, preds...)
		}
		result.orGroups = append(result.orGroups, group)
	}
	return result, nil
}

func isOperatorOnly(s string) bool {
	switch s {
	case ">=", "<=", ">", "<", "=", "^", "~":
		return true
	default:
		return false
	}
}

func parseRangeToken(token string) ([]rangePredicate, error) {
	op := ""
	rest := token
	for _, candidate := range []string{">=", "<=", ">", "<", "=", "^", "~"} {
		if strings.HasPrefix(token, candidate) {
			op = candidate
			rest = strings.TrimPrefix(token, candidate)
			break
		}
	}
	if rest == "" || strings.TrimSpace(rest) != rest {
		return nil, errors.New("version range operand is invalid")
	}
	if op == "" && rest == "*" {
		return []rangePredicate{func(Semver) bool { return true }}, nil
	}
	pv, err := parsePartialVersion(rest)
	if err != nil {
		return nil, err
	}
	ge := func(bound Semver) rangePredicate {
		return func(v Semver) bool { return CompareSemver(v, bound) >= 0 }
	}
	gt := func(bound Semver) rangePredicate {
		return func(v Semver) bool { return CompareSemver(v, bound) > 0 }
	}
	lt := func(bound Semver) rangePredicate {
		return func(v Semver) bool { return CompareSemver(v, bound) < 0 }
	}
	base := pv.full()
	switch op {
	case "":
		if pv.complete() {
			// Bare full version: exact precedence match (build ignored).
			return []rangePredicate{func(v Semver) bool { return CompareSemver(v, base) == 0 }}, nil
		}
		return []rangePredicate{ge(base), lt(pv.nextUpper())}, nil
	case ">=":
		return []rangePredicate{ge(base)}, nil
	case ">":
		if !pv.complete() {
			return []rangePredicate{ge(pv.nextUpper())}, nil
		}
		return []rangePredicate{gt(base)}, nil
	case "<":
		return []rangePredicate{lt(base)}, nil
	case "<=":
		if !pv.complete() {
			return []rangePredicate{lt(pv.nextUpper())}, nil
		}
		return []rangePredicate{func(v Semver) bool { return CompareSemver(v, base) <= 0 }}, nil
	case "=":
		if pv.complete() {
			return []rangePredicate{func(v Semver) bool { return CompareSemver(v, base) == 0 }}, nil
		}
		return []rangePredicate{ge(base), lt(pv.nextUpper())}, nil
	case "^":
		upper := caretUpper(pv)
		return []rangePredicate{ge(base), lt(upper)}, nil
	case "~":
		upper := tildeUpper(pv)
		return []rangePredicate{ge(base), lt(upper)}, nil
	default:
		return nil, errors.New("unsupported version range operator")
	}
}

func caretUpper(pv partialVersion) Semver {
	switch {
	case pv.major > 0:
		return Semver{Major: pv.major + 1}
	case pv.hasMinor && pv.minor > 0:
		return Semver{Major: 0, Minor: pv.minor + 1}
	case pv.hasMinor && pv.hasPatch && pv.patch > 0:
		return Semver{Major: 0, Minor: 0, Patch: pv.patch + 1}
	case pv.hasMinor && !pv.hasPatch:
		// ^0.0 -> <0.1.0
		return Semver{Major: 0, Minor: 1}
	case !pv.hasMinor:
		// ^0 -> <1.0.0
		return Semver{Major: 1}
	default:
		// ^0.0.0 -> <0.0.1
		return Semver{Major: 0, Minor: 0, Patch: 1}
	}
}

func tildeUpper(pv partialVersion) Semver {
	if pv.hasMinor {
		return Semver{Major: pv.major, Minor: pv.minor + 1}
	}
	return Semver{Major: pv.major + 1}
}

// RangeContains reports whether the strict semantic version matches the range.
func RangeContains(expr, version string) (bool, error) {
	v, err := ParseSemver(version)
	if err != nil {
		return false, err
	}
	r, err := ParseVersionRange(expr)
	if err != nil {
		return false, err
	}
	return r.contains(v), nil
}

// ServerAPICompatible reports whether the manifest serverApi range accepts the
// P1 platform API version (1.0.0). Syntax errors are returned for callers to
// map to manifest diagnostics.
func ServerAPICompatible(expr string) (bool, error) {
	return RangeContains(expr, platformAPISemver)
}

// ValidateVersionRange checks range syntax without evaluating compatibility.
func ValidateVersionRange(expr string) error {
	_, err := ParseVersionRange(expr)
	return err
}
