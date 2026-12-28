package compiler

import (
	"math/big"
	"strings"
	"testing"
)

func TestBlockContextBoundsReplayAndScratch(t *testing.T) {
	const src = `contract Window {
   mapping(uint256 => uint256) amount;
   function adjusted(uint256 key, uint256 delta) internal returns (uint256) {
     uint256 original = amount[key];
     uint256 changed = delta + original;
     amount[key] = changed;
     return original + changed;
   }
   function use(uint256 key, uint256 delta) returns (uint256) {
     require(block.timestamp >= 1700000000 && block.timestamp < 1700000900, "window");
     uint256 keep = 91;
     uint256 first = adjusted(key,delta);
     uint256 second = adjusted(key,delta);
     return keep + first + second + block.height;
   }
   function clock() view returns (uint256) { return block.timestamp; }
   function old(uint256 block) pure returns (uint256) { return block; }
 }`
	for replay := 0; replay < 2; replay++ {
		d := deploy(t, src)
		for _, s := range []struct {
			at     int64
			height uint64
			ok     bool
			want   uint64
		}{
			{1699999999, 23, false, 0}, {1700000000, 24, true, 91 + 12 + 24},
			{1700000899, 27, true, 91 + 36 + 27}, {1700000900, 28, false, 0},
		} {
			data, err := EncodeCall(d.fns["use"], big.NewInt(5), big.NewInt(3))
			if err != nil {
				t.Fatal(err)
			}
			r, err := d.engine.CallWithContext(acc(7), acc(7), d.addr, data, big.NewInt(0), s.height, s.at, false)
			ok := err == nil && r != nil && r.Err == nil && !r.Reverted
			if ok != s.ok || (ok && new(big.Int).SetBytes(r.ReturnValue).Uint64() != s.want) {
				t.Fatalf("replay %d at %d result %+v err %v", replay, s.at, r, err)
			}
			get, err := EncodeCall(d.fns["clock"])
			if err != nil {
				t.Fatal(err)
			}
			c, err := d.engine.CallWithContext(acc(7), acc(7), d.addr, get, big.NewInt(0), s.height, s.at, true)
			if err != nil || c == nil || c.Err != nil || new(big.Int).SetBytes(c.ReturnValue).Int64() != s.at {
				t.Fatalf("timestamp %+v %v", c, err)
			}
		}
	}
}

func TestBlockContextPureAndInvalid(t *testing.T) {
	for _, f := range []string{"block.height", "block.timestamp", "block.unknown", "block.", "block.timestamp()"} {
		for _, src := range []string{
			"contract C { function f() pure returns (uint256) { return FIELD; } }",
			"contract C { function g() internal returns (uint256) { return FIELD; } function f() pure returns (uint256) { return g(); } }",
		} {
			if _, err := Compile(strings.ReplaceAll(src, "FIELD", f)); err == nil {
				t.Errorf("accepted %s", f)
			}
		}
	}
}
