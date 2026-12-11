//go:build authoritylab

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/rs/zerolog/log"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
)

// labAuthoritySpecs reads a lab amendment profile (one authority.Spec as JSON)
// from the file named by SQC_AUTHORITY_LAB_FILE. Only a binary built with
// -tags authoritylab has this: the multi-node lab needs a checkpoint that
// exists only after its own chain has run, which a compiled record cannot
// carry. A profile for a chain that a compiled record covers is refused by
// authority.Resolve as a double match.
func labAuthoritySpecs() ([]authority.Spec, error) {
	path, set := os.LookupEnv(labAuthorityEnv)
	if !set {
		return nil, nil
	}
	if path == "" {
		return nil, fmt.Errorf("%s is set but empty", labAuthorityEnv)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", labAuthorityEnv, err)
	}
	var spec authority.Spec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("%s: %w", labAuthorityEnv, err)
	}
	log.Warn().Str("file", path).Str("network", spec.Network).
		Msg("LAB BUILD: validator authority amendment profile read from a file")
	return []authority.Spec{spec}, nil
}
