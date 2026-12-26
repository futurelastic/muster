//go:build !windows

package e2efake

// What the terminal runtime does not do yet.

func init() {
	ledger = append(ledger,
		knownFailure{runtime: "terminal", name: "echo_none", issue: 811,
			message: "record entries are [assistant], want [user assistant]"},
		knownFailure{runtime: "terminal", name: "echo_late", issue: 811,
			message: "record entries are [assistant user], want [user assistant]"},
	)
}
