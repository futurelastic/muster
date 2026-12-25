# One capture of a running turn is one animation frame: sample it many times

From muster#839, on runtime 2.1.358 on Linux.

- The spinner cycles `· ✢ * ✶ ✻ ✽`, so one of its frames is ASCII. A case
  recorded from a single capture misses the others. Sample every ~130 ms for
  several seconds and group the frames by their first character.
- A shimmer repaints two or three letters of the verb in a second colour,
  sometimes the first letters. Compare the whole verb with the glyph's colour,
  never its first letter alone.
- The colour of the glyph and verb drifts while the reply stream is silent.
  Compare the two with each other, never with a fixed colour.
- The tip row under the spinner has a no-break space after `⎿`. A screen typed by
  hand with ordinary spaces is read as a status line, and a real one is not, so a
  typed screen can show a bug that does not exist.
