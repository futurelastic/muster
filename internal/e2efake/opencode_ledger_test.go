//go:build !windows

package e2efake

// What opencode 1.x does not do yet.

func init() {
	ledger = append(ledger,
		knownFailure{runtime: "opencode-1x", name: "question_respond", issue: 812,
			message: "respond to a structured question answered 501"},
	)
}
