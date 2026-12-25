# An interactive shell may decline `exit`

A script run with `$SHELL -lic` runs after the startup files, in an interactive
shell, and `exit 78` there is a request. Measured in muster#836 on a real
multiplexer, with a job left by a startup file:

- zsh warned about the job, ended the script and reported status **0**;
- bash with `shopt -s checkjobs`, and dash and ash with a stopped job, warned and
  **carried on** with the next line;
- an EXIT trap with `exit 0` turned the status into 0 in every one of them.

`exec /bin/sh -c 'exit 78'` asks neither, with `exit 78` behind it for a machine
without `/bin/sh`. Two neighbours from the same measurement: setting a read-only
name ends the whole script in zsh and leaves dash and ash at a prompt that never
ends, so try it in a subshell first; and a global alias in zsh rewrites a word
wherever it stands unless the word is quoted (`\rm`).
