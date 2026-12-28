#!/bin/sh
# Whether launchd starts a job whose log file it cannot open, because the
# directory holding it is at mode 000 (muster #964). The installed macOS unit
# logs into the state directory (cmd/muster/service.go), and a start gives that
# directory its owner access back only once the service is running (#920).
#
# Each case loads a throwaway job that does one thing: write a marker file in a
# directory of its own. In each domain that loads jobs, a control with a
# readable log directory runs first; a domain where the control does not start
# measures nothing.
#
# Exits 0 when at least one domain gave an answer, whatever the answer is, and 1
# when none did.
set -u

[ "$(uname -s)" = Darwin ] || { echo "launchd is macOS only" >&2; exit 1; }

uid="$(id -u)"
root="$(mktemp -d)"
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"
measured=0

say() { echo "$1"; echo "$1" >>"$summary"; }

# job <domain> <case> <mode of the log directory> <log file exists: yes|no>
# -> sets STARTED to yes, no or unloaded.
job() {
	domain="$1"
	label="muster.measure964.$$.$2"
	logdir="$root/$2/state"
	marker="$root/$2/marker"
	plist="$root/$2/job.plist"
	mkdir -p "$logdir"
	[ "$4" = yes ] && : >"$logdir/muster.log"
	session=
	case "$domain" in user/*) session='<key>LimitLoadToSessionType</key><string>Background</string>' ;; esac
	cat >"$plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>$label</string>
<key>ProgramArguments</key><array><string>/bin/sh</string><string>-c</string><string>echo started >'$marker'; echo to-the-log</string></array>
<key>RunAtLoad</key><true/>
$session
<key>StandardOutPath</key><string>$logdir/muster.log</string>
<key>StandardErrorPath</key><string>$logdir/muster.log</string>
</dict></plist>
PLIST
	chmod "$3" "$logdir"
	if ! out="$(launchctl bootstrap "$domain" "$plist" 2>&1)"; then
		chmod 700 "$logdir"
		STARTED=unloaded
		echo "  bootstrap into $domain failed: $out"
		return
	fi
	STARTED=no
	for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
		[ -e "$marker" ] && { STARTED=yes; break; }
		sleep 1
	done
	echo "  launchctl print $domain/$label:"
	launchctl print "$domain/$label" 2>&1 | grep -E 'state =|last exit|runs =|spawn|reason' | sed 's/^/    /'
	launchctl bootout "$domain/$label" >/dev/null 2>&1
	chmod 700 "$logdir"
	echo "  log after the mode was restored: $(cat "$logdir/muster.log" 2>/dev/null || echo '(no file)')"
}

sw_vers
say "### launchd and a log in a directory at mode 000 (muster #964)"
n=0
for domain in "user/$uid" "gui/$uid"; do
	n=$((n + 1))
	echo "== $domain"
	job "$domain" "control$n" 700 no
	if [ "$STARTED" != yes ]; then
		say "- \`$domain\`: not measured, the control job did not start ($STARTED)"
		continue
	fi
	echo "== $domain: mode 000, no log file yet"
	job "$domain" "absent$n" 000 no
	absent="$STARTED"
	echo "== $domain: mode 000, the log file is there (an installed service)"
	job "$domain" "present$n" 000 yes
	say "- \`$domain\`: control started; mode 000 with no log file: started=$absent; with the log file there: started=$STARTED"
	measured=1
done

rm -rf "${root:?}"
[ "$measured" = 1 ] || { say "- **not measured in any domain**"; exit 1; }
