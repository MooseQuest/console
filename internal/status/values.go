package status

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"unicode"
	"unicode/utf8"
)

// Limits on the structured values a check may carry.
const (
	// MaxValues is the most entries a check's Values may hold.
	MaxValues = 16
	// MaxUnitRunes is the longest Unit, in runes.
	MaxUnitRunes = 16
)

// valueName is the allowed shape of a value name: lowercase, digits and
// underscore, starting with a letter. No dots, so a name never collides with
// dotted component keys.
var valueName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// ValidateValues checks the structured values and unit of a check. It is the
// single validator used by Ingest (pushed results) and Run (providers). A unit
// without values is rejected so stored rows never carry a dangling unit.
func ValidateValues(values map[string]float64, unit string) error {
	if len(values) == 0 {
		if unit != "" {
			return errors.New("unit requires values")
		}
		return nil
	}
	if len(values) > MaxValues {
		return fmt.Errorf("at most %d values allowed", MaxValues)
	}
	for name, v := range values {
		if !valueName.MatchString(name) {
			return fmt.Errorf("invalid value name %q: use lowercase letters, digits and underscore, starting with a letter, at most 64 characters", name)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("value %q must be a finite number", name)
		}
	}
	if utf8.RuneCountInString(unit) > MaxUnitRunes {
		return fmt.Errorf("unit longer than %d characters", MaxUnitRunes)
	}
	for _, r := range unit {
		if unicode.IsControl(r) {
			return errors.New("unit must not contain control characters")
		}
	}
	return nil
}
