package main

import (
	"fmt"
	"log"
	"strings"

	"github.com/futurelastic/muster/internal/state"
)

// logAccessRepair says, on one line, what a start gave back to the state
// directory (muster #920). Nothing was changed: nothing is said.
func logAccessRepair(done []state.ModeRepair, err error) {
	if len(done) > 0 {
		said := make([]string, len(done))
		for i, r := range done {
			said[i] = fmt.Sprintf("%s mode %04o is now %04o", r.Path, r.From.Perm(), r.To.Perm())
		}
		log.Printf("muster: the state directory had lost its owner's access, and it was given back (#920): %s",
			strings.Join(said, ", "))
	}
	if err != nil {
		log.Printf("muster: %v", err)
	}
}
