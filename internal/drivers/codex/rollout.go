package codex

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/futurelastic/muster/internal/privfs"
)

// The conversation's file (ADR 901 § 7). Codex keeps it in the seat, which is emptied
// before every start, so a session that is started again has it taken out before and put
// back after.
//
// The service is not confined, and the session can change every name below its seat. So
// the file is opened once, in a way that follows no link in any part of the path, and
// what is judged and copied is what was opened.
//
// A copy lies in the session's own folder, which the session cannot reach, and is named
// for the seat it is meant for. One for the session's own seat says that the seat's file
// may not be whole: it is used, and nothing is taken again.

const (
	rolloutPrefix = "rollout-"
	// rolloutMaxBytes bounds the file.
	rolloutMaxBytes = 1 << 30
)

const (
	rolloutNowhere = final("Codex never named a file of its conversation in its signed-in home")
	rolloutGone    = final("the file of its conversation is gone")
	rolloutNotIts  = final("the file of its conversation is not a plain file with one name in the place Codex named")
	rolloutTooBig  = final("the file of its conversation is larger than 1 GiB")
)

// rolloutPath judges the recorded path, relative to the seat, before it is used. It can
// name nothing but a file of this thread where Codex keeps conversations, so never the
// sign-in.
func rolloutPath(rel, thread string) error {
	slashed := filepath.ToSlash(rel)
	switch {
	case rel == "":
		return rolloutNowhere
	case !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || !strings.HasPrefix(slashed, codexName+"/sessions/") ||
		thread == "" || !strings.Contains(filepath.Base(rel), thread):
		return rolloutNotIts
	}
	return nil
}

func (d *Driver) rolloutCopy(key, seat string) string {
	return filepath.Join(d.sessionDir(key), rolloutPrefix+seat)
}

// takeRollout makes a copy of the session's conversation for the seat to, which is own
// or another one. The session's processes have ended, or could not be shown to have: then
// one of them can change what is in the conversation, and nothing else.
func (d *Driver) takeRollout(ctx context.Context, s *session, own, to string) error {
	rec := s.record()
	mine := d.rolloutCopy(s.key, own)
	if _, err := os.Lstat(mine); err == nil {
		if own == to {
			return nil
		}
		// The seat's file is not whole, and this is the only one that is.
		from, err := os.Open(mine)
		if err != nil {
			return err
		}
		defer from.Close()
		return d.keepRollout(ctx, from, d.rolloutCopy(s.key, to))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := rolloutPath(rec.Start.Rollout, rec.ID); err != nil {
		return err
	}
	from, err := d.openRollout(d.seats.seatDir(own), rec.Start.Rollout)
	if err != nil {
		return err
	}
	defer from.Close()
	return d.keepRollout(ctx, from, d.rolloutCopy(s.key, to))
}

// until is a file that is read until ctx ends: the close of the session, or the end of the
// service, does not wait for a long copy.
type until struct {
	ctx  context.Context
	file *os.File
}

func (u until) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.file.Read(p)
}

// keepRollout copies from into a file that appears whole or not at all.
func (d *Driver) keepRollout(ctx context.Context, from *os.File, to string) error {
	dir := filepath.Dir(to)
	tmp, err := privfs.CreateTemp(dir, ".rollout-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once it has its name
	n, err := io.Copy(tmp, io.LimitReader(until{ctx, from}, rolloutMaxBytes+1))
	if err == nil && n > rolloutMaxBytes { // it grew since it was judged
		err = rolloutTooBig
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := d.at("rollout copied"); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), to); err != nil {
		return err
	}
	return syncDir(dir)
}

// putRollout puts the copy made for the seat back into it, at the path Codex gave it. The
// seat has just been emptied, and nothing runs in it. The copy goes only once the file is
// on disk, and before anything is started: from then on the seat's file is the newer one.
func (d *Driver) putRollout(ctx context.Context, s *session, seat string) error {
	rec, mine := s.record(), d.rolloutCopy(s.key, seat)
	from, err := os.Open(mine)
	if err != nil {
		return err
	}
	defer from.Close()
	to := filepath.Join(d.seats.seatDir(seat), rec.Start.Rollout)
	if err := privfs.MkdirAll(filepath.Dir(to)); err != nil {
		return err
	}
	file, err := privfs.OpenExcl(to)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, until{ctx, from})
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := d.at("rollout put back"); err != nil {
		return err
	}
	for dir := filepath.Dir(to); dir != d.seats.seatDir(seat); dir = filepath.Dir(dir) {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	if err := os.Remove(mine); err != nil {
		return err
	}
	return syncDir(filepath.Dir(mine))
}

// dropRollouts removes the copies that were made for another seat than the session's.
func (d *Driver) dropRollouts(key, seat string) error {
	entries, err := os.ReadDir(d.sessionDir(key))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), rolloutPrefix) && e.Name() != rolloutPrefix+seat || strings.HasPrefix(e.Name(), ".rollout-") {
			if err := os.Remove(filepath.Join(d.sessionDir(key), e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
