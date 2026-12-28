package compiler

import (
	"context"
	"math/big"
	"testing"
)

func TestInlineFrameDoesNotChangeCallerState(t *testing.T) {
	const src = `contract Steps {
 mapping(uint256 => uint256) status;
 function update(uint256 id,uint256 n) internal returns (uint256) {
  uint256 other = n + 2;
  status[id] = other;
  return other;
 }
 function run(uint256 id) returns (uint256) {
  uint256 keep = 97;
  status[id] = 1;
  update(9, 5);
  status[id] += 1;
  return keep + status[id] + status[9];
 }
 }`
	d := deploy(t, src)
	r := d.call(acc(5), 0, "run", big.NewInt(12))
	if r.Err != nil || r.Reverted || new(big.Int).SetBytes(r.ReturnValue).Int64() != 106 {
		t.Fatalf("unexpected state %+v", r)
	}
	ctx := context.Background()
	tokens, err := tokenizeContext(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	old, err := compileTokens(ctx, tokens, visibilityProfile)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := MatchDeployedSource(ctx, src, old.Bytecode); !ok || err != nil {
		t.Fatal("historical source", err)
	}
}
