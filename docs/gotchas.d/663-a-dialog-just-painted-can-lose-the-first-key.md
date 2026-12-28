# A dialog that has just been painted can lose the first key sent to it

Measured on runtime 2.1.358 while building the prompt-hook check: a question was on screen, `Enter` was sent
in the same moment, and the question stayed standing. The next send went nowhere, so the check reported that
the *following* dialog never stood. It passed one run in four.

**Rule:** anything that types into a dialog it has just watched appear waits about a second first, and reads
back that the dialog left before it goes on (a composer *and* an idle state, not a composer alone: one is
drawn under a turn that still runs).
