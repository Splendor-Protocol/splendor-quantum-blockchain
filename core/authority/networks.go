package authority

import "slices"

// compiled is every amendment this build carries. Ordinary builds carry none,
// so every chain keeps its historical rules. Only the cutover release adds the
// complete, reviewed record for its network (fields in Spec, values from
// export-checkpoint; see docs/VALIDATOR_AUTHORITY_SWITCH.md).
var compiled = []Spec{}

// Compiled returns the amendments this build carries.
func Compiled() []Spec { return slices.Clone(compiled) }
