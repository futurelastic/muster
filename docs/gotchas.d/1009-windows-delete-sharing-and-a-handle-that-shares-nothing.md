# On Windows, sharing for delete does not let a rename through, and a held handle may not stop a read

Both measured on a hosted runner (#1009), beside
`1008-windows-open-file-cannot-be-renamed-over.md`.

- **A rename over an open file was refused even when the reader shared it for
  delete** (read, write and delete, which a runtime built on another standard
  library may do). That reader's own reads did not fail. So the writer needs the
  wait whatever opened the file.
- **A handle that shared nothing did not refuse a later `os.Open`.** A test that
  holds a file that way and expects the read to wait therefore passes without any
  wait; one such test for the stored model list is still in the tree
  (`TestCatalogFile_AReadWaitsForAHandleThatSharesNothing`). Why the open was
  allowed is not established. Test a read by racing it against the replacement.

The wait is `privfs.Open`, `privfs.ReadFile` and `privfs.Replace`
(`internal/privfs/inuse_windows.go`), used for the stored model list, a session's
sign-in file and the stored grant.
