- **A hook-flagged write dialog on a narrow pane is read as a prompt** (muster
  #825, the terminal driver). Below 38 columns the runtime cuts the dialog's
  overflow row (`↑ 48 more lines · flagged …`). The driver did not know the cut
  form, so the session reported no prompt and could not be answered through the
  API. Panes of 18 columns and wider now read. **What to do:** nothing.
