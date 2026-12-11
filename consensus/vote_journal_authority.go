package consensus

import (
	"fmt"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

// CheckAuthority refuses a journal whose value lock above an authority
// amendment's checkpoint is for a block, or a proof-of-lock, that the
// replacement set did not produce. authorized(height, addr) is the
// amendment's rule: true when addr may seal and vote at height.
//
// The journal records no signer. A data directory copied from the retired
// validator to the replacement one (the simplest way to give the replacement
// the chain up to H) carries the retired validator's journal, and with it a
// lock at H+1 on a block the retired key proposed but did not commit. The
// replacement would restore that lock as its own, rebroadcast a block no
// node accepts and stall, or, on two-phase chains, vote for it. A journal the
// replacement wrote itself only ever locks blocks the replacement set sealed.
func (j *VoteJournal) CheckAuthority(checkpoint uint64, authorized func(height uint64, addr qcrypto.Address) bool) error {
	if j == nil || authorized == nil {
		return nil
	}
	refuse := func(h uint64, what string) error {
		return fmt.Errorf("vote journal %s holds a lock at height %d, above the authority checkpoint %d, %s: "+
			"it was written under another validator key (a data directory copied from the retired validator?). "+
			"Start once with --clear-vote-journal-at-height %d if this validator never signed at that height",
			j.path, h, checkpoint, what, h)
	}
	if h, _, hash, ok := j.Last(); ok && h > checkpoint {
		if body, has := j.LoadProposal(); has && body.Header.Height == h && body.Hash == hash &&
			!authorized(h, body.Header.ValidatorAddr) {
			return refuse(h, fmt.Sprintf("on a block sealed by %s", body.Header.ValidatorAddr))
		}
	}
	if h, _, hash, votes, body, ok := j.loadPOLWithProposal(); ok && h > checkpoint {
		if body != nil && body.Hash == hash && !authorized(h, body.Header.ValidatorAddr) {
			return refuse(h, fmt.Sprintf("with a proof-of-lock for a block sealed by %s", body.Header.ValidatorAddr))
		}
		for _, v := range votes {
			if v != nil && !authorized(h, v.ValidatorAddr) {
				return refuse(h, fmt.Sprintf("with a proof-of-lock vote from %s", v.ValidatorAddr))
			}
		}
	}
	return nil
}
