# A dead pane scrolls its first line out of view

A pane kept by `remain-on-exit` draws "Pane is dead (status N, …)" on its bottom
row by scrolling up one line, so whatever stood on the top row leaves the visible
screen. Measured in muster#836 on a real multiplexer: a three-line refusal printed
by the create wrapper, on an otherwise empty 80-column pane, was captured without
its first line, and so without the words that said it was a refusal.

Start a message a program prints just before it exits with a blank line.
