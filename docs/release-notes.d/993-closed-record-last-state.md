- **A closed record says what the session was doing and who closed it** (muster
  #993). `GET /v1/sessions/closed` and `session.closed` carry `lastState`
  (`status`, `at`), `foundAtStart` (the end was found by the service's start-up
  read) and `closedFor` (who asked for a close, with the `reason` the close
  gave: `DELETE …/sessions/{id}?reason=`). Each is absent when not known. To
  keep the state fresh, the service now lists each local runtime about once a
  minute when nothing else has, and keeps the states in a new `session-states`
  document. **What to do:** nothing.
