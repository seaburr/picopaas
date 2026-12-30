package kube

import (
	"math/big"
	"strings"
)

var suffixes = map[string]string{"n": "1/1000000000", "u": "1/1000000", "m": "1/1000", "k": "1000", "M": "1000000", "G": "1000000000", "T": "1000000000000",
	"P": "1000000000000000", "E": "1000000000000000000", "Ki": "1024", "Mi": "1048576", "Gi": "1073741824", "Ti": "1099511627776", "Pi": "1125899906842624", "Ei": "1152921504606846976"}

// quantity is an amount as Kubernetes writes it: "250m", "1.5", "512Mi", "1e3".
type quantity string

func (q quantity) rat() *big.Rat {
	n := strings.TrimRight(string(q), "numkKMGTPEi")
	r, ok := new(big.Rat).SetString(n)
	if !ok { // the API server only hands out amounts it could read
		return new(big.Rat)
	}
	if by, ok := new(big.Rat).SetString(suffixes[string(q)[len(n):]]); ok {
		r.Mul(r, by)
	}
	return r
}

// milli is an amount of CPU in thousandths, rounded; halves go to the even side, as in Python.
func (q quantity) milli() int64 {
	r := q.rat()
	r.Mul(r, big.NewRat(2000, 1))
	twice := new(big.Int).Div(r.Num(), r.Denom()) // floor(2x)
	n := new(big.Int).Rsh(twice, 1)
	if twice.Bit(0) == 1 && (!r.IsInt() || n.Bit(0) == 1) {
		n.Add(n, big.NewInt(1))
	}
	return n.Int64()
}

// mi is an amount of memory in whole MiB.
func (q quantity) mi() int64 {
	r := q.rat()
	return new(big.Int).Div(r.Num(), new(big.Int).Lsh(r.Denom(), 20)).Int64()
}
