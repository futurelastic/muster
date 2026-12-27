package codex

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"

	"github.com/futurelastic/muster/internal/state"
)

// SeatReport is what `muster doctor` says of the seats: counts and seat ids, never
// an address or a path.
type SeatReport struct {
	Accounts, Seats, Free, Held, SignInRequired int
	// NotSettled are the seats whose session is over and that have not been
	// confirmed empty. The service tries again when it starts.
	NotSettled []string
	// KeptBack are those of them whose session may have left something running that the
	// service cannot ask the system about. They stay so until the machine starts again.
	KeptBack []string
	// Unknown is how many seat folders the register does not know. A running
	// service has one during a sign-in, and removes the rest when it starts.
	Unknown int
	// RegisterLost is true when there are seat folders and no register.
	RegisterLost bool
}

// InspectSeats reads the register and looks at the folders. It changes nothing, so
// it may run beside the service.
func InspectSeats(stateDir string) (SeatReport, error) {
	var rep SeatReport
	seats := filepath.Join(stateDir, folderName, seatsName)
	folders, err := seatFoldersIn(seats)
	if errors.Is(err, fs.ErrNotExist) {
		return rep, nil // the runtime has never started here
	}
	if err != nil {
		return rep, errors.New("the folder of the signed-in homes cannot be read")
	}
	var doc registerDoc
	// The folder is there (the seats are in it), so opening it makes nothing.
	store, err := state.Open(filepath.Join(stateDir, folderName))
	found := false
	if err == nil {
		found, err = store.Load(registerName, &doc)
	}
	if err != nil {
		return rep, errors.New("the register of the signed-in homes cannot be read")
	}
	if !found {
		rep.Unknown, rep.RegisterLost = len(folders), len(folders) > 0
		return rep, nil
	}
	if err := doc.check(); err != nil {
		return rep, err
	}
	rep.Accounts, rep.Seats = len(doc.Accounts), len(doc.Seats)
	unsettled := func(s seatRecord) {
		if clear, err := s.clear(); s.Tree == treeKept && s.Label == "" && (err != nil || !clear) {
			rep.KeptBack = append(rep.KeptBack, s.ID)
		} else {
			rep.NotSettled = append(rep.NotSettled, s.ID)
		}
	}
	for _, s := range doc.Seats {
		if s.Left != "" { // whatever its sign-in: the service has still to settle it
			unsettled(s)
			continue
		}
		switch s.State {
		case seatFree:
			if lookAtSignIn(filepath.Join(seats, s.ID)) == signInGone {
				rep.SignInRequired++
			} else {
				rep.Free++
			}
		case seatHeld:
			rep.Held++
		case seatSignInRequired:
			rep.SignInRequired++
		default:
			unsettled(s)
		}
	}
	for _, id := range folders {
		if !slices.ContainsFunc(doc.Seats, func(s seatRecord) bool { return s.ID == id }) {
			rep.Unknown++
		}
	}
	return rep, nil
}
