package zm_test

import (
	"bytes"
	"fmt"

	"github.com/townsendmerino/zm"
)

func ExampleDiff() {
	oldSrc := []byte(`package mathutil

func Clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func Abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
`)
	newSrc := []byte(`package mathutil

func Abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func Clamp(v, lo, hi int) int {
	if lo > hi {
		lo, hi = hi, lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
`)

	res := zm.Diff(oldSrc, newSrc)
	st := res.Stats()
	fmt.Printf("changes=%v moveBlocks=%d added=%d deleted=%d moved=%d\n",
		res.HasChanges(), st.MoveBlocks, st.LinesAdded, st.LinesDeleted, st.LinesMoved)
	// Output:
	// changes=true moveBlocks=1 added=4 deleted=1 moved=6
}

func ExampleMerge3() {
	base := []byte(`package auth

func CheckToken(tok string) bool {
	if len(tok) < 8 {
		return false
	}
	return tok[:3] == "zm_"
}

func NormalizeRole(role string) string {
	if role == "" {
		return "guest"
	}
	if role == "root" {
		return "admin"
	}
	return role
}
`)
	// Branch "ours" moves CheckToken below NormalizeRole and raises min token length to 12:
	ours := []byte(`package auth

func NormalizeRole(role string) string {
	if role == "" {
		return "guest"
	}
	if role == "root" {
		return "admin"
	}
	return role
}

func CheckToken(tok string) bool {
	if len(tok) < 12 {
		return false
	}
	return tok[:3] == "zm_"
}
`)
	// Branch "theirs" edits CheckToken in its original position:
	theirs := []byte(`package auth

func CheckToken(tok string) bool {
	if len(tok) < 8 {
		return false
	}
	return tok[:4] == "zmp_"
}

func NormalizeRole(role string) string {
	if role == "" {
		return "guest"
	}
	if role == "root" {
		return "admin"
	}
	return role
}
`)

	res := zm.Merge3(base, ours, theirs)
	fmt.Printf("conflicts=%v transported=%d\n%s", res.HasConflicts, res.MovesTransported, res.Merged)
	// Output:
	// conflicts=false transported=1
	// package auth
	//
	// func NormalizeRole(role string) string {
	// 	if role == "" {
	// 		return "guest"
	// 	}
	// 	if role == "root" {
	// 		return "admin"
	// 	}
	// 	return role
	// }
	//
	// func CheckToken(tok string) bool {
	// 	if len(tok) < 12 {
	// 		return false
	// 	}
	// 	return tok[:4] == "zmp_"
	// }
}

func ExampleCreatePatch() {
	oldBytes := []byte("version = 1\nmode = \"fast\"\n")
	newBytes := []byte("version = 2\nmode = \"fast\"\nverified = true\n")

	patch, err := zm.CreatePatch(oldBytes, newBytes)
	if err != nil {
		panic(err)
	}
	reconstructed, err := zm.ApplyPatch(oldBytes, patch)
	if err != nil {
		panic(err)
	}
	fmt.Printf("magic=%s match=%v\n", string(patch[:4]), bytes.Equal(reconstructed, newBytes))
	// Output:
	// magic=ZMP1 match=true
}
