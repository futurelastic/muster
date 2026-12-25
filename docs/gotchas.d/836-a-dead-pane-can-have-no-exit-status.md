# A dead pane can have no exit status for a while

About one pane in a hundred that ends within milliseconds reads dead
(`#{pane_dead}` 1) with an empty `#{pane_dead_status}`, and stays so until
another child of the multiplexer's server ends. Waiting or polling longer does
not help; `run-shell true` on that server does. No wrapper is needed to cause it.

Measured by the review of muster#836 on multiplexer 3.3a and 3.4, where a test
that expected the status failed in 7 of 20 and 2 of 12 runs. Another machine lost
none in 240 panes, so a green run of repeats does not show it is gone.

A test that reads the status of a short-lived pane must read it this way (see
`deadPane` in the live environment tests). Code that reads an empty status as 0
reads a failure as success (muster#850).
