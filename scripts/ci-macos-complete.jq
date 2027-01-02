# One definition of a complete macOS run, shared by scripts/release-macos-guard.sh
# and (#1051) any later check of the same question.
#
# A job is `partial` when the whole job was skipped, or when ANY step was
# skipped: a session branch leaves a group of steps out when its change does
# not touch what they are built or run from (#1050, scripts/ci-macos-needed.sh).
# No step-name list to keep, and it fails closed.
#
#   unacquired  finished with no steps and no runner: the provider never
#               acquired a Mac (#865)
#   left_out    any step of the job was skipped
#   kind        completed success/neutral without a skipped step is ok;
#               skipped/neutral with left_out is partial; a cancelled job that
#               never ran is unacquired; every other completed outcome is bad;
#               anything not completed is running (a missing result, #865)
def unacquired: (.steps | length) == 0 and ((.runner_name // "") == "");
def left_out: any(.steps[]?; .conclusion == "skipped");
def kind:
  if .status == "completed" then
    if .conclusion == "skipped" then "partial"
    elif .conclusion == "success" or .conclusion == "neutral" then
      if left_out then "partial" else "ok" end
    elif .conclusion == "cancelled" and unacquired then "unacquired"
    else "bad" end
  else "running" end;

# The one job that is the macOS result (#1051): judged by name, so the gate job
# (skipped on a branch, on a pull request or when it already passed) cannot
# make a run partial or complete by itself.
def mac_jobs: .jobs[] | select(.name == "muster service plist (macOS)");

# A run is complete when its macOS job is listed and every step of it ran.
def complete: [mac_jobs] | length > 0 and all(.[]; kind == "ok");
