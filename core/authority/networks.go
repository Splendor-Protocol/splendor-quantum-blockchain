package authority

// compiled is every amendment this build carries. Ordinary builds carry none,
// so every chain keeps its historical rules. Only the cutover release adds the
// complete, reviewed record for its network (fields in Spec, values from
// export-checkpoint; see docs/VALIDATOR_AUTHORITY_SWITCH.md). A node started
// with --authority-network NAME refuses to start unless this list holds a
// complete record for NAME matching its chain.
var compiled = []Spec{}

// Compiled returns a copy of the amendments this build carries.
func Compiled() []Spec {
	out := make([]Spec, len(compiled))
	for i, s := range compiled {
		s.Validators = append([]string(nil), s.Validators...)
		out[i] = s
	}
	return out
}
