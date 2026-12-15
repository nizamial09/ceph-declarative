package rgw

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// byteSize captures a quota size scalar from YAML verbatim, whether it was written as a bare integer
// (1073741824), a quoted integer ("1073741824"), the sentinel -1, or a unit-suffixed string
// ("500GiB"). The raw text is parsed lazily by parseByteSize so both Validate and Apply share one
// parser.
type byteSize struct {
	raw string
}

// UnmarshalYAML records the scalar's text without interpreting it, so an unquoted integer and a
// quoted size string decode uniformly. KnownFields strictness on the parent still applies.
func (b *byteSize) UnmarshalYAML(node *yaml.Node) error {
	b.raw = node.Value
	return nil
}

// unitMultiplier maps a (case-insensitive) size unit to its byte multiplier, distinguishing binary
// (KiB=1024) from decimal (KB=1000) units. The bool is false for an unknown unit.
func unitMultiplier(unit string) (int64, bool) {
	switch strings.ToUpper(unit) {
	case "B":
		return 1, true
	case "KB":
		return 1_000, true
	case "KIB":
		return 1 << 10, true
	case "MB":
		return 1_000_000, true
	case "MIB":
		return 1 << 20, true
	case "GB":
		return 1_000_000_000, true
	case "GIB":
		return 1 << 30, true
	case "TB":
		return 1_000_000_000_000, true
	case "TIB":
		return 1 << 40, true
	case "PB":
		return 1_000_000_000_000_000, true
	case "PIB":
		return 1 << 50, true
	}
	return 0, false
}

// parseByteSize parses a size into a byte count. It accepts a bare byte integer (>= -1, where -1
// means unlimited) and unit-suffixed non-negative integers (binary or decimal units). A unit-suffixed
// value may not be negative, a bare value may not be below -1, and the result is checked for int64
// overflow.
func parseByteSize(raw string) (int64, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, fmt.Errorf("empty size")
	}

	split := len(text)
	for split > 0 {
		c := text[split-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			split--
			continue
		}
		break
	}
	numberPart := strings.TrimSpace(text[:split])
	unit := strings.TrimSpace(text[split:])

	value, err := strconv.ParseInt(numberPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: not an integer", raw)
	}

	if unit == "" {
		if value < -1 {
			return 0, fmt.Errorf("invalid size %q: must be -1 (unlimited) or >= 0", raw)
		}
		return value, nil
	}

	if value < 0 {
		return 0, fmt.Errorf("invalid size %q: a unit-suffixed size must be >= 0", raw)
	}
	multiplier, ok := unitMultiplier(unit)
	if !ok {
		return 0, fmt.Errorf("invalid size %q: unknown unit %q", raw, unit)
	}
	if value != 0 && value > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("invalid size %q: overflows int64", raw)
	}
	return value * multiplier, nil
}
