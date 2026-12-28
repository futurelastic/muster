- **A paced relaunch keeps each session's list of sent messages** (muster #978,
  every runtime a run can act on). The resumed session's `GET …/sessions/{id}/sent`
  started empty, though it was the same conversation; the run now moves the list
  with the request numbers, after the same proof. A close and resume by hand still
  starts an empty list. A row's `error` can now name the sent messages, alone or
  with the request numbers. **What to do:** nothing; a client that assumed every
  listed message was sent after the session's `startedAt` should not.
