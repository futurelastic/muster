- **`marker` is deprecated: a session's icon belongs at the end of its `name`** (muster #934, every runtime).
  `marker` on a create, `marker` on a session and `markers` in a rule's `appliesTo` still work as before and leave
  in a later version; the OpenAPI document marks them, and `muster doctor` warns (`config.markers`) about each
  rule that names a marker. **What to do:** first scope those rules by `agents` or `runtimes`, because a rule that
  names a marker does not match an icon that is only in `name`; then put the icon at the end of `name`, stop
  sending `marker`, and read the icon from the name.
