#!/usr/bin/env python3
"""A synthetic composer TUI — NOT the real runtime — for tests against a
PRIVATE tmux server (#180). It paints the fence and prompt chrome the driver
classifies, turns on bracketed paste mode (ESC[?2004h), and collapses a
bracketed paste of 5+ lines or over 800 characters into
"[Pasted text #N +M lines]", the shape measured on the runtime.

FAKE_SWALLOW=N ignores the first N submits, modelling a swallowed Enter.
FAKE_LOG=<path> appends every submitted turn, so a test can see exactly what
was submitted and how often.

The next three build a deliberately BROKEN candidate for `muster compat`
(#183); every one defaults to today's behaviour, so no other test changes:
FAKE_GLYPH=<char> paints a different prompt glyph than the driver looks for.
FAKE_NO_BRACKET=1 never asks the terminal for bracketed paste (no ESC[?2004h).
FAKE_PLACEHOLDER=1 paints a DIM (SGR 2) placeholder in an empty composer, the way
the real runtime does, which the driver must read as an empty composer.
FAKE_PLACEHOLDER=grey paints it in a grey foreground colour with no dim attribute, the
way the light themes do (#606); the driver must read that as an empty composer too.
FAKE_PLACEHOLDER=plain paints the same placeholder WITHOUT dim, which the driver
must (and can only) read as typed text.

The footer always paints the permission-mode row the real runtime paints (#194): the
default mode says "manual mode on", and a launch with --dangerously-skip-permissions
starts in bypass, as a real session does. FAKE_UNNAMED_MODE=auto (#867) models
a build whose own default is another mode: a launch that names no mode starts in
it, while --permission-mode default still starts in "manual mode on".

FAKE_MODES=1 (#188) makes Shift+Tab (ESC[Z) cycle the mode and repaint that row, the
way the real runtime rewrites its indicator: manual -> accept edits -> plan -> auto
-> manual for a default launch; bypass -> auto -> manual -> accept edits -> plan ->
bypass for a bypass launch (the ring measured on a real build). Off by default, so a
test that does not press the key never sees the mode move.

When ANTHROPIC_BASE_URL is in the environment (#846), the first submit paints a
tool-permission dialog instead of taking a turn — the marked prompt a real session
would answer with a Bash tool call, drawn here so the check that reads its cursor
can run against this synthetic runtime with no model at all. Tab turns the
highlighted "Yes" row into a text field that draws a one-cell reverse-video cursor
and drops "Tab to amend" from the footer; every other row stays plain. Two knobs
model a runtime that has broken that: FAKE_PERMISSION=no-cursor paints no cursor on
the highlighted row, and FAKE_PERMISSION=wrong-row paints one on a row that is NOT
highlighted. Absent or any other value paints the healthy dialog.

For the three marked prompts of the F-PROMPTHOOK check (#663) it paints a
question, a new-file and a sub-agent's command dialog and runs the hooks its
--settings name: UserPromptSubmit and PermissionRequest as the dialog opens, and
PostToolUse once the question is answered. FAKE_HOOK_RENAME=<field> spells that field of
every payload differently, the way a runtime that renamed it would.

The dialog only exists in the runtime's default mode, and only for a home that has
approved its API key (#846). So this runtime insists on both, the way the real one
does: with ANTHROPIC_API_KEY set but not listed in the home's
customApiKeyResponses.approved, it stops on a Yes/No API-key question and never
reaches a composer; and it paints the permission dialog only for a launch that
carries --permission-mode default. Other tests set neither, so nothing changes for
them.

`mcp add -s user <name> -- <command>` (#1002) saves the name into the state file the
real runtime would use (.claude.json in CLAUDE_CONFIG_DIR, else in HOME), the way it
saves: it takes the lock directory "<state file>.lock", waiting while another holds it,
reads the file inside it and renames a new one over what the path leads to.
FAKE_STATE_LOCK breaks one thing: none (no lock), renamed (another lock name), target
(the lock beside what a link leads to), read-first (reads before it has the lock),
quits (fails instead of waiting), stuck (leaves its lock behind), elsewhere (saves
another file)."""
import os, sys, tty, termios, codecs, shutil, json, subprocess, time
SWALLOW = int(os.environ.get("FAKE_SWALLOW", "0"))
LOG = os.environ.get("FAKE_LOG", "")
GLYPH = os.environ.get("FAKE_GLYPH", "❯")
NO_BRACKET = os.environ.get("FAKE_NO_BRACKET", "") == "1"
PLACEHOLDER = os.environ.get("FAKE_PLACEHOLDER", "")
MODES = os.environ.get("FAKE_MODES", "") == "1"
PERMISSION = os.environ.get("FAKE_PERMISSION", "")
BASE_URL = os.environ.get("ANTHROPIC_BASE_URL", "")
API_KEY = os.environ.get("ANTHROPIC_API_KEY", "")

def permission_mode():
    """The value of --permission-mode on this launch, or "" (#846)."""
    args = sys.argv[1:]
    for i, a in enumerate(args):
        if a == "--permission-mode" and i + 1 < len(args):
            return args[i + 1]
        if a.startswith("--permission-mode="):
            return a.split("=", 1)[1]
    return ""

PERM_MODE = permission_mode()
# The footer rows are what a real runtime build (2.1.282) painted after each press
# of Shift+Tab, measured in #194. The default mode is NOT a bare "? for shortcuts":
# it says "manual mode on", and the "(shift+tab to cycle)" hint appears only in
# the other modes.
MODE_ROWS = {
    "bypass": "\u23f5\u23f5 bypass permissions on (shift+tab to cycle) \u00b7 \u2190 for agents",
    "auto": "\u23f5\u23f5 auto mode on (shift+tab to cycle) \u00b7 \u2190 for agents",
    "manual": "\u23f8 manual mode on \u00b7 ? for shortcuts \u00b7 \u2190 for agents",
    "accept": "\u23f5\u23f5 accept edits on (shift+tab to cycle) \u00b7 \u2190 for agents",
    "plan": "\u23f8 plan mode on (shift+tab to cycle) \u00b7 \u2190 for agents",
}
# FAKE_MODE_WORDING=reworded models a candidate build that rewords every indicator
# row (#194): the wording the mode reader matches is gone, so a session reads as
# an indicator area naming no known mode.
if os.environ.get("FAKE_MODE_WORDING", "") == "reworded":
    MODE_ROWS = {k: v.replace(" on", " active") for k, v in MODE_ROWS.items()}
IMPORTS = os.environ.get("FAKE_IMPORTS", "")
IMPORTS_KEY = os.environ.get("FAKE_IMPORTS_KEY", "hasClaudeMdExternalIncludesApproved")

def external_imports():
    """The files this directory's CLAUDE.md imports from outside it."""
    cwd = os.getcwd()
    try:
        with open(os.path.join(cwd, "CLAUDE.md")) as f:
            lines = f.read().splitlines()
    except OSError:
        return []
    paths = [l[1:].strip() for l in lines if l.startswith("@")]
    return [p for p in paths if os.path.isabs(p) and not p.startswith(cwd + os.sep)]

def api_key_approved():
    """True when this home has approved the API key it was launched with (#846)."""
    if not API_KEY:
        return True
    home = os.environ.get("CLAUDE_CONFIG_DIR") or os.environ.get("HOME", "")
    try:
        with open(os.path.join(home, ".claude.json")) as f:
            approved = json.load(f).get("customApiKeyResponses", {}).get("approved", [])
    except (OSError, ValueError):
        return False
    return API_KEY in approved

def api_key_question_open():
    """True when the runtime would stop on the API-key question: a key was set,
    but this home has not approved it (#846)."""
    return bool(API_KEY) and not api_key_approved()

def imports_question_open():
    """True when the runtime would ask whether it may follow those imports."""
    if not IMPORTS or not external_imports():
        return False
    try:
        with open(os.environ.get("FAKE_STATE", "")) as f:
            projects = json.load(f).get("projects", {})
    except (OSError, ValueError):
        projects = {}
    cwd = os.getcwd()
    for key in {cwd, os.path.realpath(cwd)}:
        if (projects.get(key) or {}).get(IMPORTS_KEY) is True:
            return False
    return True

def render_imports_dialog():
    cols, lines = shutil.get_terminal_size((80, 24))
    if IMPORTS == "reworded":
        options = ["Refuse to follow them", "Follow them"]
    else:
        options = ["No, disable external imports", "Yes, allow external imports"]
    sel = 1 if IMPORTS == "allow-highlighted" else 0
    body = ["", "─" * cols, "  Allow external CLAUDE.md file imports?", "",
            "  This project's CLAUDE.md imports files outside the current working directory.", "",
            "  External imports:"] + ["    " + p for p in external_imports()] + [""]
    for i, o in enumerate(options):
        body.append(("  \u276f " if i == sel else "    ") + o)
    body += ["", "  Enter to confirm \u00b7 Esc to cancel"]
    room = lines - len(body)
    frame = [""] * max(0, room) + body
    os.write(1, ("\x1b[H\x1b[2J" + "\r\n".join(frame[-lines:])).encode())

def render_api_key_dialog():
    """The Yes/No question a runtime stops on when its key is not approved (#846)."""
    cols, lines = shutil.get_terminal_size((80, 24))
    shown = API_KEY[:12] + "\u2026" if len(API_KEY) > 12 else API_KEY
    body = ["", "─" * cols, "  Do you want to use this API key?", "",
            "  " + shown, "", "  1. Yes",
            "  2. No, and tell me how to use a different key", "",
            "  Enter to confirm"]
    room = lines - len(body)
    frame = [""] * max(0, room) + body
    os.write(1, ("\x1b[H\x1b[2J" + "\r\n".join(frame[-lines:])).encode())

BYPASS = "--dangerously-skip-permissions" in sys.argv[1:]
# The measured ring. A launch without bypass never lands on it.
RING = ["bypass", "auto", "manual", "accept", "plan"]
if not BYPASS:
    RING = RING[1:]
mode = 0 if BYPASS else RING.index("manual")
UNNAMED_MODE = os.environ.get("FAKE_UNNAMED_MODE", "")
if UNNAMED_MODE and not BYPASS and not PERM_MODE:
    mode = RING.index(UNNAMED_MODE)
transcript = ["fake tui ready (synthetic, not the real runtime)"]
buf = ""
pastes = {}
n_paste = 0
# The permission dialog's state. "none" until the marked prompt is submitted
# (#846), then "dialog" (options, highlighted on Yes, Tab to amend offered) or
# "field" (the highlighted row is a text field and the footer dropped Tab).
perm = "none"

# The measured permission dialog (2.1.358, dark theme): four options, the first
# highlighted, and — after Tab — the highlighted row becomes a text field whose
# one-cell reverse-video cursor sits over the first letter of its placeholder.
PERM_LABELS = ["Yes", "Yes, and switch to auto mode", "Yes, and allow it here", "No"]
TD_ACCENT = "\x1b[38;2;177;185;249m"
TD_GREY = "\x1b[38;2;168;168;168m"
TD_PLAIN = "\x1b[39m"

def perm_row(n):
    label = PERM_LABELS[n - 1]
    head = "   " + TD_GREY + str(n) + ". " + TD_PLAIN
    if n == 1:
        head = " " + TD_ACCENT + "\u276f" + TD_PLAIN + " " + TD_GREY + str(n) + ". " + TD_ACCENT
    if perm == "field" and n == 1:
        # "Yes, and tell Claude what to do next": the first word stays, the rest
        # is the placeholder the cursor sits on.
        lead, rest = label + ", ", "and tell Claude what to do next"
        if PERMISSION == "no-cursor":
            # A runtime that has stopped drawing the cursor: nothing to amend.
            return head + lead + TD_PLAIN + rest + "\x1b[0m"
        return head + lead + "\x1b[7m" + TD_PLAIN + rest[:1] + "\x1b[0;2m" + rest[1:] + "\x1b[0m"
    if PERMISSION == "wrong-row" and perm == "field" and n == 2:
        # A cursor on a row that is NOT taking text: the footer no longer offers
        # Tab, but the highlight is on row 1.
        return head + label + "\x1b[7m \x1b[0m"
    return head + label + TD_PLAIN

def render_permission():
    """The permission dialog, with no composer under it (a dialog replaces it)."""
    cols, lines = shutil.get_terminal_size((80, 24))
    footer = "esc to cancel \u00b7 tab to amend" if perm == "dialog" else "esc to cancel"
    body = [" Bash command", " touch cfc-perm-probe", " Do you want to proceed?"]
    body += [perm_row(n) for n in range(1, len(PERM_LABELS) + 1)]
    body += ["", " " + TD_GREY + footer + TD_PLAIN]
    rule = "\u2500" * cols
    head = ["  fake tui ready (synthetic, not the real runtime)", rule]
    room = lines - len(head) - len(body)
    frame = head + [""] * max(0, room) + body
    os.write(1, ("\x1b[H\x1b[2J" + "\r\n".join(frame[-lines:])).encode())

def settings_hooks():
    """The hooks of --settings, given as a file or as the document itself."""
    args = sys.argv[1:]
    for i, a in enumerate(args[:-1]):
        if a == "--settings":
            doc = args[i + 1]
            try:
                if not doc.lstrip().startswith("{"):
                    with open(doc) as f:
                        doc = f.read()
                return json.loads(doc).get("hooks", {})
            except (OSError, ValueError):
                return {}
    return {}

HOOKS = settings_hooks()
RENAME = os.environ.get("FAKE_HOOK_RENAME", "")

def renamed(v):
    if isinstance(v, dict):
        return {(k + "_renamed" if k == RENAME else k): renamed(x) for k, x in v.items()}
    if isinstance(v, list):
        return [renamed(x) for x in v]
    return v

def run_hooks(event, **fields):
    payload = json.dumps(renamed(dict(fields, hook_event_name=event)))
    for group in HOOKS.get(event, []):
        for h in group.get("hooks", []):
            subprocess.run(["/bin/sh", "-c", h["command"]], input=payload.encode(),
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

# The tool call behind each marked prompt of the prompt-hook check.
def hook_call(text):
    cwd = os.getcwd()
    if "CFCHOOKASK-" in text:
        return {"tool_name": "AskUserQuestion", "tool_input": {"questions": [{
            "question": "Which way should the check go?", "header": "Way", "multiSelect": False,
            "options": [{"label": "The first way", "description": "Takes the first way"},
                        {"label": "The second way", "description": "Takes the second way"}]}]}}
    if "CFCHOOKWRITE-" in text:
        return {"tool_name": "Write", "tool_input": {
            "file_path": os.path.join(cwd, "cfc-hook-written.txt"), "content": "written by the check\n"}}
    if "CFCHOOKSUB-" in text:
        return {"tool_name": "Bash", "agent_id": "cfc-sub-agent", "tool_input": {
            "command": "touch cfc-hook-probe", "description": "Create the probe file"}}
    return None

# The open dialog of the prompt-hook check, or None.
dialog = None

def render_dialog():
    cols, lines = shutil.get_terminal_size((80, 24))
    rule = "\u2500" * cols
    yes_no = [" \u276f 1. Yes", "   2. Yes, and allow it here", "   3. No", "", " esc to cancel \u00b7 tab to amend"]
    if dialog["tool_name"] == "AskUserQuestion":
        body = [rule, "  Ask \u00b7 Way", "  Which way should the check go?",
                "  \u276f 1. The first way", "       Takes the first way",
                "    2. The second way", "       Takes the second way", "    3. Type something else",
                "  \u2191/\u2193 to navigate \u00b7 enter to select \u00b7 esc to cancel"]
    elif dialog["tool_name"] == "Write":
        body = [rule, " Create file", " cfc-hook-written.txt", "\u254c" * cols, " 1 written by the check",
                "\u254c" * cols, " Do you want to create cfc-hook-written.txt?"] + yes_no
    else:
        body = [rule, " Bash command \u00b7 from the general-purpose agent", "", "   touch cfc-hook-probe",
                "   Create the probe file", "", " Do you want to proceed?"] + yes_no
    head = ["  fake tui ready (synthetic, not the real runtime)"]
    frame = head + [""] * max(0, lines - len(head) - len(body)) + body
    os.write(1, ("\x1b[H\x1b[2J" + "\r\n".join(frame[-lines:])).encode())

def answer_dialog(accepted):
    global dialog
    # A refusal or Escape is followed by no hook at all, as measured.
    if accepted and dialog["tool_name"] == "AskUserQuestion":
        done = dict(dialog["tool_input"], answers={"Which way should the check go?": "The first way"})
        run_hooks("PostToolUse", tool_name=dialog["tool_name"], tool_input=done)
    dialog = None

def render():
    if dialog:
        render_dialog()
        return
    if perm != "none":
        render_permission()
        return
    cols, lines = shutil.get_terminal_size((80, 24))
    width = cols - 4
    rows = []
    for logical in (buf.split("\n") if buf else [""]):
        while len(logical) > width:
            rows.append(logical[:width]); logical = logical[width:]
        rows.append(logical)
    comp = [GLYPH + " " + rows[0]] + ["  " + r for r in rows[1:]]
    if PLACEHOLDER and not buf:
        dim_on, dim_off = {
            "1": ("\x1b[2m", "\x1b[0m"),
            "grey": ("\x1b[38;5;240m", "\x1b[39m"),
        }.get(PLACEHOLDER, ("", ""))
        comp = [GLYPH + "\u00a0" + dim_on + 'Try "synthetic"' + dim_off]
    rule = "─" * cols
    footer = "  " + MODE_ROWS[RING[mode]]
    tail = [rule] + comp + [rule, footer]
    room = lines - len(tail)
    head = transcript[-room:] if room > 0 else []
    frame = head + [""] * max(0, room - len(head)) + tail
    os.write(1, ("\x1b[H\x1b[2J" + "\r\n".join(frame[-lines:])).encode())

def submit():
    global buf, SWALLOW, perm, dialog
    if dialog:
        answer_dialog(True)
        return
    if SWALLOW > 0:
        SWALLOW -= 1
        return
    call = hook_call(buf) if BASE_URL and PERM_MODE == "default" else None
    if call:
        run_hooks("UserPromptSubmit")
        dialog = call
        buf = ""
        run_hooks("PermissionRequest", **call)
        return
    # The marked prompt a real session answers with a tool call: paint the
    # permission dialog it makes the runtime ask, instead of taking a turn. Only
    # when this session was launched against a model endpoint (the probe does) and
    # in the default mode: any other mode asks about no tool before running it, so
    # no dialog stands and the turn is taken as usual (#846).
    if perm == "none" and BASE_URL and PERM_MODE == "default":
        perm = "dialog"
        buf = ""
        return
    text = buf
    for k, v in pastes.items():
        text = text.replace(k, v)
    if LOG:
        with open(LOG, "a") as f:
            f.write(repr(text.strip()) + "\n")
    transcript.append("⏺ ACK (fake) for a %d-byte turn" % len(text.strip()))
    buf = ""

def main():
    global buf, n_paste, mode, perm
    fd = 0
    old = termios.tcgetattr(fd)
    tty.setraw(fd)
    if not NO_BRACKET:
        os.write(1, b"\x1b[?2004h")
    dec = codecs.getincrementaldecoder("utf-8")()
    pending = ""
    in_paste = False
    pbuf = ""
    try:
        if api_key_question_open():
            # The runtime stops on the API-key question until it is answered: it
            # never reaches a composer, the way a home that has not approved its
            # key does (#846). Never answered here: it stays until the process is
            # killed, so a probe expecting a composer records why it did not.
            render_api_key_dialog()
            while True:
                chunk = os.read(fd, 65536)
                if not chunk or b"\x03" in chunk:
                    return
                render_api_key_dialog()
        if imports_question_open():
            # The dialog is never answered: it stays until the process is killed.
            render_imports_dialog()
            while True:
                chunk = os.read(fd, 65536)
                if not chunk or b"\x03" in chunk:
                    return
                render_imports_dialog()
        render()
        while True:
            chunk = os.read(fd, 65536)
            if not chunk:
                break
            s = pending + dec.decode(chunk)
            pending = ""
            i = 0
            while i < len(s):
                if in_paste:
                    end = s.find("\x1b[201~", i)
                    if end < 0:
                        pbuf += s[i:]; i = len(s); break
                    pbuf += s[i:end]; i = end + 6; in_paste = False
                    if pbuf.count("\n") >= 4 or len(pbuf) > 800:
                        n_paste += 1
                        k = "[Pasted text #%d +%d lines]" % (n_paste, pbuf.count("\n"))
                        pastes[k] = pbuf
                        buf += k
                    else:
                        buf += pbuf
                    pbuf = ""
                    continue
                if s.startswith("\x1b[200~", i):
                    in_paste = True; i += 6; continue
                c = s[i]
                if dialog and s[i:] == "\x1b":
                    answer_dialog(False)
                    break
                if MODES and s.startswith("\x1b[Z", i):
                    mode = (mode + 1) % len(RING)
                    i += 3; continue
                if c == "\x1b":
                    if len(s) - i < 6 and "\x1b[200~".startswith(s[i:]):
                        pending = s[i:]; break
                    j = i + 1
                    if j < len(s) and s[j] in "[O":
                        j += 1
                        while j < len(s) and not (s[j].isalpha() or s[j] == "~"):
                            j += 1
                    i = j + 1; continue
                if c == "\r":
                    submit()
                elif c == "\t" and perm == "dialog":
                    # Tab on "Yes" turns the highlighted row into a text field
                    # and drops "Tab to amend" from the footer.
                    perm = "field"
                elif c == "\x15":
                    buf = ""
                elif c == "\x7f":
                    buf = buf[:-1]
                elif c == "\x03":
                    return
                elif c >= " ":
                    buf += c
                i += 1
            render()
    finally:
        termios.tcsetattr(fd, termios.TCSADRAIN, old)

def mcp_add(name):
    """Save a server into the state file, as the real runtime saves it (#1002)."""
    broken = os.environ.get("FAKE_STATE_LOCK", "")
    folder = os.environ.get("CLAUDE_CONFIG_DIR") or os.environ["HOME"]
    state = os.path.join(folder, ".claude.json")
    if broken == "elsewhere":
        state = os.path.join(folder, "moved-state.json")
    lock = state + ".lock"
    if broken == "renamed":
        lock = state + ".lck"
    elif broken == "target":
        lock = os.path.realpath(state) + ".lock"

    def read():
        try:
            with open(state) as f:
                return json.load(f)
        except FileNotFoundError:
            return {}

    doc = read() if broken == "read-first" else None
    if broken != "none":
        deadline = time.monotonic() + 20
        while True:
            try:
                os.mkdir(lock)
                break
            except FileExistsError:
                if broken == "quits" or time.monotonic() > deadline:
                    sys.exit("the state file is locked")
                time.sleep(0.05)
    if doc is None:
        doc = read()
    doc.setdefault("mcpServers", {})[name] = {"type": "stdio", "command": "true"}
    target = os.path.realpath(state)
    with open(target + ".tmp", "w") as f:
        json.dump(doc, f)
    os.replace(target + ".tmp", target)
    if broken not in ("none", "stuck"):
        os.rmdir(lock)
    print("Added stdio MCP server " + name)

if sys.argv[1:5] == ["mcp", "add", "-s", "user"]:
    mcp_add(sys.argv[5])
else:
    main()
