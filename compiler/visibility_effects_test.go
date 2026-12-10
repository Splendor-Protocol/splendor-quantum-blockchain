package compiler

import (
	"math/big"
	"testing"
)

func TestDeclaredFunctionSurface(t *testing.T) {
	d := deploy(t, `contract Example {
		uint256 value;
		function plus(uint256 x) private pure returns(uint256){ return x+1; }
		function set(uint256 x) internal { value=plus(x); }
		function save(uint256 x) external { set(x); }
		function read() public view returns(uint256){return value;}
		function deposit() public payable returns(uint256){return msg.value;}
	}`)
	if len(d.fns) != 3 {
		t.Fatalf("ABI has %d entries", len(d.fns))
	}
	d.mustCall(acc(1), 0, "save", big.NewInt(12))
	if value := new(big.Int).SetBytes(d.mustCall(acc(1), 0, "read").ReturnValue); value.Int64() != 13 {
		t.Fatalf("public wrapper stored %s", value)
	}
	if res := d.call(acc(1), 1, "save", big.NewInt(42)); res.Err == nil {
		t.Fatal("nonpayable function accepted value")
	}
	for _, sig := range []string{"plus(uint256)", "set(uint256)"} {
		sel := FunctionSelector(sig)
		r, _ := d.engine.CallWithContext(acc(1), acc(1), d.addr, append(sel[:], make([]byte, 32)...), big.NewInt(0), 1, 0, false)
		if r.Err == nil {
			t.Fatalf("internal selector %s was dispatched", sig)
		}
	}
	if value := new(big.Int).SetBytes(d.mustCall(acc(1), 3, "deposit").ReturnValue); value.Int64() != 3 {
		t.Fatalf("payable function received %s", value)
	}
}

func TestFunctionEffects(t *testing.T) {
	for _, src := range []string{
		"function write() public view {v=1;}",
		"function read() private pure returns(uint256){return v;}",
		"function who() public pure returns(address){return msg.sender;}",
		"function pay(address asset,address to) public view {qrc20Transfer(asset,to,1);}",
		"function credit() internal {v=2;} function wrapper() public view {credit();}",
		"function helper() internal pure view returns(uint256){return 1;}",
		"function helper() public private {v=3;}",
	} {
		if _, err := Compile("contract Bad {uint256 v; " + src + "}"); err == nil {
			t.Fatalf("invalid declaration compiled: %s", src)
		}
	}
}
