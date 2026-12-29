# On Windows, "write a temporary file, then rename" still races a reader

`os.Open` shares a file for reading and writing, not for delete. On Windows that
breaks the usual atomic replacement from both sides while the two overlap:

- the reader fails with "The process cannot access the file because it is being
  used by another process" (`ERROR_SHARING_VIOLATION`);
- the writer's `os.Rename` onto the file fails with "Access is denied".

Measured on a hosted runner with one reader and one writer of a small file in a
loop (#1008): about half the writes and several hundred reads failed in two
seconds. Elsewhere neither happens, so only a Windows run shows it.

`privfs.Open`, `privfs.ReadFile` and `privfs.Replace` wait it out
(`internal/privfs/inuse_windows.go`); the stored model list, a session's sign-in
file and the stored grant use them (#1009). Other files this repository replaces
by rename have not all been checked. One that another process or goroutine can
read while it is written needs the same treatment.

Two more measurements on the same runner (#1009):

- Sharing for delete does not let the writer through. The rename was refused
  while a reader held the file open for read, write and delete, which is how a
  runtime built on another standard library may open it. That reader's own reads
  did not fail.
- A handle that shares nothing did **not** refuse a later `os.Open` there, so a
  test that holds the file that way and expects the read to wait passes without
  any wait. Why is not established. Test a read by racing it against the
  replacement.
