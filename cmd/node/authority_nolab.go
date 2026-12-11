//go:build !authoritylab

package main

import (
	"fmt"
	"os"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
)

// labAuthoritySpecs: a release binary carries compiled amendments only. The
// lab variable is refused rather than ignored, so a lab profile can never be
// believed active on a binary that does not read it.
func labAuthoritySpecs() ([]authority.Spec, error) {
	if _, set := os.LookupEnv(labAuthorityEnv); set {
		return nil, fmt.Errorf("%s is set, but this binary was built without -tags authoritylab and reads only compiled amendments", labAuthorityEnv)
	}
	return nil, nil
}
