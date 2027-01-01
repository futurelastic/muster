#!/bin/sh
# Writes .gocache-part, the label setup-go keys this job's Go cache on (#1048).
#
# The key is go.mod plus this file, and the file holds the label and today's
# UTC date: setup-go only matches a key exactly and never saves again after a
# hit, so a key without the date ages. Labels name what is compiled; the two
# race-tmux parts compile one package, so they share one label.
set -eu
label=${1:?label}
case "$label" in
race-tmux-*) label=race-tmux ;; # one package, one compile, one cache
esac
printf '%s %s\n' "$label" "$(date -u +%Y-%m-%d)" > .gocache-part
