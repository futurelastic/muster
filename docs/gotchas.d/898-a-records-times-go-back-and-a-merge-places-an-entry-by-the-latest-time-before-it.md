# A record's times go back, and a merge places an entry by the latest time before it

A record page merges several files by taking, each time, the file whose next entry is oldest. A file is always taken
in file order, so an entry stamped earlier than the one before it does not move up: it is placed by the latest time
up to it in that file's scan. Times do go back in real records (measured on one machine: 43 of 17,138 conversation
lines, by up to 89 minutes).

So any shortcut that reasons about "everything newer than T" from raw stamps is wrong, and so is one that computes
that running time over entries the reader leaves out: a repeated row, or on a backward read a call whose result lies
past the cursor. The running time also depends on where the scan starts.

Test such a change against the plain reader over many generated records, with `turnsTailStart` shrunk as well, so
the window boundary is crossed (muster #898).
