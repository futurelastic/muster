# A refused question can leave nothing but a `false`

The runtime's browser-tools question stores its answer in
`claudeInChromeDefaultEnabled`. "Yes" also writes a `has…` flag. "No" writes
that one key, as `false`, and nothing else. A rule that carries answers by their
true flags never sees a "no", and the question comes back in every folder.

- Measure both answers before deciding how an answer is carried: take the state
  file before and after, once per option, and compare.
- To bring this question up offline, a scratch home needs all of: the extension's
  folder under the browser's profile, the runtime's cached feature flags in the
  state file, and a made-up subscription sign-in. With any one missing no
  question is asked, so a "no dialog" result proves nothing until the same
  fixture has been seen asking (muster#212). muster#788 covers the rest of the
  set-up.
- Measured on 2.1.358, Linux, for muster#887.
