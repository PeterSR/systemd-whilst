# whilst

Keep your Linux machine in the state your rules ask for, for as long as their conditions hold.

```toml
include = ["preset:upower", "preset:networkmanager"]

[fact.home]
expr = "ssid == 'MyHomeWifi'"

[[rule]]
name    = "home-on-mains"
while   = "ac && home"
inhibit = ["sleep", "handle-lid-switch"]
units   = ["syncthing.service"]

[[rule]]
name    = "just-unplugged"
while   = "!ac && since('ac') < duration('30m')"
inhibit = ["handle-lid-switch"]
enter   = [{ notify = "Lid will not suspend for 30 minutes" }]
```

`whilst` watches facts about the machine (power, network, lid, systemd units, the clock, and anything else on D-Bus or behind a command) and evaluates rules written in [CEL](https://cel.dev). While a rule matches, its outputs are kept true: an inhibitor lock is held, a unit is running. When the rule stops matching, the outputs are released and whatever whilst changed is undone. Rules can also run actions once, when they start or stop matching.

Think Tasker or ControlPlane for a Linux desktop, built on systemd and D-Bus. It replaces [systemd-block-sleep](https://github.com/PeterSR/systemd-block-sleep).

See [DESIGN.md](DESIGN.md) for the model and the reasoning behind it.

## Install

Requires Linux with systemd (logind and a user manager) and D-Bus. Download `whilst-linux-amd64` from the [latest release](https://github.com/PeterSR/systemd-whilst/releases/latest), then:

```sh
chmod +x whilst-linux-amd64
./whilst-linux-amd64 install
```

`whilst install` copies the binary to `~/.local/bin/whilst`, installs the systemd user service and starts it. If the binary already sits in a directory on your `PATH` (for example after `go install`), it is used where it is. To upgrade, run `install` again from the new binary.

`whilst doctor` checks the setup (buses, the service, logind and its permissions, the config) and says what to fix.

From source (Go 1.25+):

```sh
make install           # builds, then runs ./whilst install
# or
go install github.com/PeterSR/systemd-whilst/cmd/whilst@latest && whilst install
```

Then write `~/.config/whilst/config.toml` (start from [examples/config.toml](examples/config.toml)) and check it:

```sh
whilst check
whilst status
```

The service reloads the config by itself when the file or any file it includes changes, half a second after the last write. A config that does not load is not applied: whilst keeps the running one and shows the error in `whilst status` and `whilst doctor`. Deleting the config file is not applied either; to run with no rules, empty the file or run `whilst reload` after deleting it. `whilst reload` reloads at once and prints the result (`systemctl --user reload whilst` also works), and `whilst run --no-watch` turns automatic reloading off.

Without a config file whilst runs with no rules, and `whilst ensure` still works.

## Concepts

**Facts** are named values that whilst keeps current, each with the time it last changed. **Rules** have a `while` condition over facts. While it is true, the rule's **outputs** are held. When it becomes true or false, the rule's `enter` or `exit` **actions** run once.

The difference between outputs and actions is whether there is anything to undo. A lock or a running unit has an "off", so it is an output and whilst releases it for you. A notification has none, so it is an action.

whilst works by reconciling, not by reacting to transitions: after every change it works out what should be held right now and makes it so. A missed signal, a crash or a suspend is corrected on the next evaluation.

## Facts

Every fact is declared in config with exactly one source.

| Source | Value | Re-read when |
|---|---|---|
| `dbus = { service, path, interface, property, bus }` | the property | it changes (PropertiesChanged), the service restarts, triggers |
| `dbus_signal = { member, interface, path, sender, bus, arg }` or `{ match = "..." }` | the signal body, or argument `arg` | the signal arrives |
| `unit = "name.service"` or `{ name, bus }` | the unit's ActiveState, like `"active"` | it changes, triggers |
| `command = "shell command"` | trimmed stdout (`output = "stdout"`), exit status as a bool (`"status"`), or parsed JSON (`"json"`) | triggers |
| `file = "/path"` | trimmed contents | the file changes (not under `/sys`, `/proc`, `/dev`), polled every 5s by default |
| `bluetooth = "5C:17:CF:62:3A:4D"` | whether the device is in Bluetooth range, as a bool | triggers, polled every 30s by default |
| `expr = "CEL"` | the expression over other facts | any input changes |
| `state = ["a", "b"]` or `state = true` (then `initial` is required) | set only by `set` actions | a rule sets it |
| `state_machine = ["a", "b"]` with `transitions = [...]` | the current state | a transition is taken (see [State machines](#state-machines)) |

`bus` is `system` (default for D-Bus sources) or `session`/`user` (default for units).

Triggers for sources that can be re-read:

- `on_dbus = ["match rule", ...]` and `on_dbus_session = [...]`: re-read when a matching signal arrives.
- `every = "30s"`: re-read on an interval.

A `bluetooth` fact opens a connection to the device's SDP channel and is true if the device answers within `timeout` (default `"15s"`). A phone with its screen off misses a single try now and then (each gives up after about 5s), so a read tries again while time is left. It needs no pairing and no root, and a phone with Bluetooth on answers even when it is not discoverable. "In range" is Bluetooth's range, roughly 5 to 15 m indoors, not a set distance: the signal strength that would give one can only be read as root. If the device is off or away, the fact is false; it shows an error only when the machine cannot try at all (no Bluetooth support). Each read brings up a short-lived link to the device, so keep `every` at tens of seconds.

```toml
[fact.phone_near]
bluetooth = "5C:17:CF:62:3A:4D"   # bluetoothctl devices lists addresses

[[rule]]
name    = "phone-near"
while   = "phone_near"
linger  = "2m"               # ride out a missed answer
inhibit = ["gnome-idle"]
```

Other fact keys:

- `type`: `bool`, `int`, `uint`, `double`, `string`, `list`, `map` or `dyn` (default). Values are converted where it is obvious (`"1"` to `true`), and CEL type-checks rules against it.
- `transform`: a CEL expression applied to the raw value, which it sees as `value`. For example `transform = "!value"`.
- `initial`: the value before the first read. For facts that are read (D-Bus properties, units, commands, files) it is only a guess, and rules reading the fact wait for a real reading. For `dbus_signal` and `state` facts, which are never read, it is taken as the real value; a state fact defaults to its first allowed value.
- Durations in config always need a unit: `"30s"`, `"5m"`, `"1h"`.
- `event = true` (on `dbus_signal` facts, and on import facts, where it counts the occurrences the exporter reports and the real changes of a plain export): every signal counts, even one with the same body as the last. `since('fact')` restarts at each one, and rules with `on` run once per signal. Without it, a signal that repeats its body (a button, a "device added" ping) is seen only the first time.
- `debounce = "5s"`: a change must hold this long before it counts. Blips shorter than that are ignored. Works on `expr` facts too, which is often the best place for it (`home` rather than `ssid`).

If a read fails, the fact keeps its last good value and `status` shows the error.

### Presets

Common facts ship inside the binary as ordinary config: `include = ["preset:upower"]`. Run `whilst presets` to list them and `whilst presets upower` to read one.

| Preset | Facts |
|---|---|
| `upower` | `ac` (on mains), `battery` (percent) |
| `logind` | `lid` (closed), `docked` |
| `networkmanager` | `connection` (primary connection name), `ssid`, `online`, `metered` |
| `bluez` | `bluetooth_on` (the first adapter is powered) |

Other files can be included by path, relative to the including file.

## Rules

```toml
[[rule]]
name     = "unique-name"        # optional; used in status, logs and state
while    = "CEL condition"      # required, except with on
on       = "event-fact"         # optional; run enter actions once per event instead (see Events)
hold     = "CEL condition"      # optional; once matching, keep matching while this is true
priority = 10                   # optional; higher first
linger   = "1m"                 # optional; keep matching this long after the condition ends
inhibit  = [...]                # outputs: any number
units    = [...]
enter    = [{ ... }, ...]       # actions: optional
exit     = [{ ... }, ...]
```

Any other key is an error, so a misspelt output is caught at load.

### Conditions

Conditions are [CEL](https://github.com/google/cel-spec/blob/master/doc/langdef.md). Facts are variables. Also available:

- `since('fact')`: how long ago the fact last changed, as a duration. A fact never seen to change is treated as having changed long ago.
- `now` (timestamp), and `hour`, `minute`, `weekday` (1 is Monday) in local time.

A comparison like `since('ac') < duration('30m')` costs nothing: whilst works out when it will flip and wakes up exactly then. Conditions that use the clock in other ways (`hour >= 21`) are re-checked every 30 seconds, and `whilst check` says so.

Two settings can go at the top of the main config: `tick = "30s"` (how often clock-dependent conditions are re-checked) and `settle = "3s"` (how long whilst waits at start for every fact to be read before the first evaluation).

If a condition cannot be evaluated (for example a fact has no value yet), the rule keeps its previous state and `status` shows the error. The same goes for a condition that reads a fact whose value is still a guess (an `initial` value, or one remembered from before a reboot): whilst does not act on it until the fact has really been read.

### Hold

`hold` gives a rule hysteresis. The rule starts only when `while` is true, but once it matches it stays on for as long as `while` or `hold` is true. This keeps a rule from flapping around a threshold:

```toml
[[rule]]
name    = "save-power"
while   = "battery < 20"     # start below 20%
hold    = "battery < 30"     # and keep going until 30%
inhibit = ["idle"]
```

`status` marks a rule that matches only through its hold, and `why` shows both conditions. `since()` thresholds in `hold` are scheduled exactly, like those in `while`. Adding or changing `hold` on an unnamed rule gives it a new name, as editing `while` does. A named rule keeps its state across edits, so if it matches when you reload, a new `hold` can keep it on even though the new `while` has not been true yet.

### Linger

`linger = "1m"` keeps a rule matching for a minute after its condition (`while`, or `hold` if it has one) turns false: its outputs stay held and its exit actions wait. If the condition turns true again within that minute, the rule simply carries on, with no exit or enter actions. Use it to bridge the moment when one rule hands over to another and the new state is not fully visible yet. For example, plugging a closed laptop into a monitor that also powers it brings power at once but the monitor a few seconds later. Without a linger on the lid rule, the lid lock is gone in between and logind suspends. The linger also applies when a condition ends by time (`since(...)`), and survives a restart of whilst.

Give rules that have actions a `name` (names starting with `ensure:` are reserved). Rule state is remembered by name; an unnamed rule is named after its content, so editing it (other than `priority` or `linger`) makes it a new rule (its exit actions run, then the new rule's enter actions). When a reload removes a rule that matched, its exit actions run. A rule removed while whilst was not running gets no exit actions, because whilst no longer knows them.

### Events

A rule with `on` reacts to each occurrence of an [event fact](#facts) instead of holding something while a condition is true. It runs its `enter` actions when the event occurs and `while`, if given, holds at that moment. It cannot have outputs, `exit`, `hold` or `linger`.

```toml
[fact.power_button]
dbus_signal = { member = "PowerButtonPressed", interface = "org.example.Buttons" }
event = true

[[rule]]
name  = "dock-button"
on    = "power_button"
while = "docked"
enter = [{ command = "loginctl lock-session" }]
```

Events that arrive before whilst next evaluates (usually only those a few milliseconds apart, at most about a second while it waits for related updates) run the actions once. Reading the value of an event fact in an ordinary condition is rarely what you want, since it stays what the last event carried; `whilst check` warns about it.

### Outputs

| Output | Effect while the rule matches |
|---|---|
| `inhibit = ["sleep", ...]` | Holds a blocking logind inhibitor lock. Types: `sleep`, `idle`, `shutdown`, `handle-lid-switch`, `handle-power-key`, `handle-suspend-key`, `handle-hibernate-key`, `handle-reboot-key`. `gnome-idle` instead holds a gnome-session idle inhibitor (see below). |
| `units = ["name.service", { name = "x.service", bus = "system" }, ...]` | Keeps units running. A plain name is a user unit; a table `{ name, bus }` with `bus = "system"` is a system unit (`bus = "user"` or `"session"` is a user unit). |

When several rules want the same output, their wishes are merged: one lock covers the union of all wanted types, and a unit runs while any rule wants it. When the merged set of lock types changes, the new lock is taken before the old one is released.

In `whilst status`, a unit shown as held is one whilst has claimed for a rule; it may since have stopped. Units are started when a rule starts wanting them and stopped when no rule wants them any more, but only if whilst started them. A unit that was already running is left running. A unit that stops while wanted (it crashed, or you stopped it) is not restarted until no rule wants it and then one does again: crash recovery is systemd's job (`Restart=`), and overriding a manual stop would be rude.

System units are started and stopped on the system bus with the same calls as user units, and polkit decides whether you may. By default it asks for an administrator password, which whilst cannot answer, so a system unit needs a polkit rule that allows it. For example, in `/etc/polkit-1/rules.d/50-whilst-example.rules` (replace `USERNAME`):

```js
polkit.addRule(function(action, subject) {
  if (action.id == "org.freedesktop.systemd1.manage-units" &&
      action.lookup("unit") == "example.service" &&
      (action.lookup("verb") == "start" || action.lookup("verb") == "stop") &&
      subject.user == "USERNAME" && subject.local && subject.active)
    return polkit.Result.YES;
});
```

```toml
[[rule]]
name  = "example"
while = "ac"
units = [{ name = "example.service", bus = "system" }]
```

Status and `whilst why` show a system unit as `system:example.service` (`whilst why system:example.service`). Without a polkit rule, the unit shows the error `not allowed: needs a polkit rule for this unit`, and whilst tries again later like any output it could not apply. A unit name on the system bus and the same name on the user bus are different units, each owned on its own.

Note on GNOME: GNOME blanks, locks and idle-suspends from its own idle handling, which reads gnome-session's inhibitor list and ignores logind's `idle` lock. To keep the screen on in GNOME, use `gnome-idle`: whilst asks gnome-session for an idle inhibitor (`org.gnome.SessionManager.Inhibit`) and lifts it when no rule wants it. gnome-session drops it if gnome-session itself restarts; whilst notices and takes it again. Outside a GNOME session it shows an error and is retried.

Note on lids: with logind's default `LidSwitchIgnoreInhibited=yes`, a `sleep` lock does not stop the lid from suspending. Only `handle-lid-switch` does.

### Actions

```toml
enter = [
  { notify = "Short text" },
  { notify = { summary = "Title", body = "Details", urgency = "low" } },
  { command = "shell command", timeout = "1m" },   # gets WHILST_RULE, WHILST_EVENT and WHILST_CAUSE; output goes to the journal
  { dbus_call = { service = "org.freedesktop.login1", path = "/org/freedesktop/login1",
                  method = "org.freedesktop.login1.Manager.Hibernate", args = [false], signature = "b" } },
  { set = { mode = "away" } },                     # writes state facts
]
```

Actions run one at a time, in the order listed, and one rule's exit actions finish before the next rule's enter actions start. A slow command therefore delays the actions after it. The exception is `set`, which is applied immediately, before the rule's other actions run, so that the next evaluation already sees the new state.

`WHILST_CAUSE` says why the actions run, as one line such as `ac: true -> false` or `ssid: "home" -> "phone"; trip: "idle" -> "waiting" (by transition)`: the facts the rule depends on that changed, directly or through `expr` facts and state machines, or something like `since('ac') passed 30m0s`. `whilst why RULE` shows the same as `because ...`.

A `command` may start a background job (`some-app &`): whilst returns when the shell exits and leaves the job running. The job still belongs to the whilst service, though, and stops when the service stops or restarts. To start something that should outlive it, use `systemd-run --user some-app`.

### State machines

When the past cannot be read from the current facts, use a `state_machine` fact. It holds one of its states, and only its transitions move it:

```toml
[fact.carry]
state_machine = ["off", "protecting", "done"]   # the first is the initial state
transitions = [
  { from = "off",        to = "protecting", when = "!ac" },
  { from = "protecting", to = "done",       when = "!lid" },
  { from = "protecting", to = "done",       after = "30m", do = [{ notify = "Lid protection over" }] },
  { from = "*",          to = "off",        when = "ac" },
]

[[rule]]
while   = "carry == 'protecting'"
inhibit = ["handle-lid-switch"]
```

Unplugging starts the protection; opening the lid or 30 minutes end it, and only plugging in again resets it. The `done` state matters: transitions follow conditions, not changes, so with only `off` and `protecting`, opening the lid while unplugged would go to `off` and straight back to `protecting`, because `!ac` still holds.

A transition has `from` (a state, a list, or `"*"` for any other state), `to`, and `when` (a condition), `after` (time spent in the current state) or both. `do` lists actions that run each time the transition is taken. In each evaluation the first transition in file order that leaves the current state and whose conditions hold is taken, and then the next one from the new state, so a chain of transitions that already hold happens at once. Outputs stay with rules, which read the state like any fact. `since('carry')` is the time since the last transition, and `after` is scheduled exactly.

A machine keeps its state across restarts of whilst and reloads (if the state still exists), and starts over in its initial state after a reboot. `set` actions cannot write it. `whilst why carry` shows the state and the transitions out of it, with any condition that cannot be evaluated.

Before state machines, the same was written with a `state` fact and one rule with a `set` action per transition. That still works, and a `state` fact is the right tool when rules really do decide the value.

### Root without running whilst as root

whilst runs as you and never as root. To have it do something that needs root, split it in three: whilst decides when (an ordinary rule), a fixed root-owned unit does the work (no arguments for anyone to steer), and a polkit rule lets your user start and stop exactly that unit. whilst then holds the unit with a `units` output on the system bus.

**Waking the machine at a time.** Setting a wake alarm needs root. Let systemd do it with a timer whilst can arm and disarm:

```ini
# /etc/systemd/system/night-wake.timer
[Timer]
OnCalendar=*-*-* 03:00
WakeSystem=true

# /etc/systemd/system/night-wake.service
[Service]
Type=oneshot
ExecStart=/usr/bin/true
```

Allow `start` and `stop` of `night-wake.timer` in a polkit rule like the one under [Outputs](#outputs), then:

```toml
[[rule]]
name  = "wake-for-work"
while = "work_queued"
units = [{ name = "night-wake.timer", bus = "system" }]
```

While work is queued the timer is armed and the machine wakes at 03:00, where other rules can keep it awake (`inhibit`) and suspend it when the work is done (a `dbus_call` to logind's `Suspend`). Writing to `/sys/class/rtc/rtc0/wakealarm` directly would also work with a udev rule, but that alarm is shared by the whole machine, so a careless write cancels someone else's wake-up.

**Taking passwordless sudo away.** Granting root cannot be made safe by a rule engine: anything that can grant it is root. Keep the grant a deliberate act with a password, and let whilst only take it away, for example when you lock the screen or leave home:

```ini
# /etc/systemd/system/sudo-revoke.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/rm -f /etc/sudoers.d/90-temporary
```

```toml
[[rule]]
name  = "revoke-sudo"
while = "locked || !home"
units = [{ name = "sudo-revoke.service", bus = "system" }]
```

The polkit rule must allow both `start` and `stop` of `sudo-revoke.service` without a password: whilst starts it when the rule starts matching (which revokes) and stops it when the rule ends (which does nothing, and lets the next match revoke again). If the grant is a unit of its own, give the revoke unit `Conflicts=` on it so that revoking also stops the grant. Note `RuntimeMaxSec=` has no effect on `Type=oneshot` units, so a grant with a time limit needs a long-running unit or a timer.

## Command line

```
whilst run [--config PATH] [--debug] [--no-watch]
                                       run the engine (the user service does this)
whilst status [--json]                 facts, rules and outputs right now
whilst why TARGET                      why an output is or is not held, or why a rule
                                       does or does not match
whilst check [PATH]                    load and type-check a config
whilst ensure [DURATION] OUTPUT=VALUE... [--while CEL] [--until TIME] [--name NAME]
              [--pid PID] [-- COMMAND...]
whilst events [--since CURSOR|DURATION] [--follow] [--json] [SELECTOR...]
                                       the event log: what changed and why
whilst events --levels [--json] [SELECTOR...]
                                       the current state of every track
whilst events --cursor                 print the log's current cursor
whilst wait SELECTOR... [--since CURSOR | --level] [--timeout DURATION] [--json]
                                       wait for an event (or, with --level, a state)
whilst release ID | NAME | --all       drop temporary rules
whilst reload                          re-read the config
whilst presets [NAME]                  list or print presets
whilst install                         install the binary and user service, or upgrade
whilst uninstall                       stop and remove the user service
whilst doctor                          check the setup and say what to fix
whilst version
```

`whilst ensure` adds a temporary rule that wins over every config rule:

```sh
whilst ensure 2h inhibit=sleep                     # for two hours
whilst ensure --until 22:00 inhibit=sleep,idle     # until a time
whilst ensure inhibit=sleep -- make -j8            # while a command runs (exit code is passed on)
whilst ensure inhibit=sleep --pid 4242             # while a process lives
whilst ensure --while '!ac' inhibit=idle           # while a condition holds, until released
whilst ensure 1h units=system:example.service      # a system unit, if a polkit rule allows it
```

`ensure` applies the rule before it returns, and with a command it refuses to start the command if a lock could not be taken. A condition that cannot be checked yet (a fact not read since start) is not a refusal: the rule applies as soon as it can. Rules tied to a command or pid end when that `whilst ensure` process exits; if the whilst service restarts meanwhile, the rule is added again automatically. SIGTERM and SIGHUP sent to `whilst ensure` are passed on to the command. Other temporary rules survive restarts of whilst, unless their `--while` condition no longer compiles against the config (a reload keeps such a rule in its current state instead). Signals that were ignored when `whilst ensure` started (for example under `nohup`) stay ignored, for it and for the command.

### Events and waiting

`whilst events` reads the event log the service keeps in memory (the last 1000 events of this run): one line per event with the time, kind, name (`name [id]` for a temporary rule), `previous -> state` and the cause. A track that disappeared (a rule removed by a reload, a temporary rule dropped) shows as `removed`; that removal event is matched only by selectors without a `=STATE` (`=removed` matches a track whose state or value really is `removed`, never a removal). `--json` prints one JSON object per line.

```sh
whilst events                          # everything kept
whilst events --since 5m rule.match    # the last five minutes of rule changes
whilst events --follow                 # keep reading; Ctrl-C ends it (exit 130)
whilst events --levels                 # the current states
whilst events --cursor                 # the position of the newest event
```

`--since` (also on `wait`) takes a cursor (`RUN:SEQ`, as `--cursor` prints), a duration such as `5m` (a plain number is hours), or `@UNIXMS`. `--cursor` and `--levels` fail with a clear message while whilst is stopping, and so does a `wait` that starts then; a running `--follow` or `wait` just notices the stop and waits for the restart. `--follow` prints a notice line when events may have been missed (the service restarted, or its log dropped them) and when the service stops or comes back.

A selector is `KIND[:NAME][=STATE]`, and several are ORed. `KIND` is a glob (`rule.match`, `rule.*`, `output.held`), `NAME` and `STATE` match exactly (a name or state longer than 400 bytes is rejected: the log never keeps one, so it could not match). The first `:` starts the name and the first `=` after it starts the state, so `fact.value:env=A=b` is name `env`, state `A=b`, and `output.held:inhibit:sleep=held` is name `inhibit:sleep`. A state is only valid on kinds that have one (not on edges such as `rule.fired`, except `machine.moved`). A rule name containing `=` needs `--selector-json`, which takes a JSON list of `{"kind", "name", "state"}` objects (or one object), and can be repeated.

`whilst wait SELECTOR...` blocks until an event matches and prints it. It is edge-only: it reacts to events after it starts, or after `--since CURSOR`, so this cannot miss an event the trigger causes:

```sh
c=$(whilst events --cursor); trigger; whilst wait rule.match:backup=matched --since "$c"
```

With `--level` it first checks the current states and exits at once, printing the level, if one matches a selector that has a `=STATE`; otherwise it waits like before. `--level` and `--since` cannot be combined. Exit codes: 0 on a match, 1 on timeout (`--timeout`, default `1h`, `0` for no limit; a value that rounds to zero is rejected), 2 on an error, and 128 plus the signal number when a signal ended it (130 for Ctrl-C, 143 for SIGTERM, 129 for SIGHUP). After a signal the command exits within two seconds even if whilst or the output is stuck, and a second signal exits at once. `wait` waits for the event, so a state that was reached briefly counts even if the current levels show it has since changed (this also holds for `--level` after a restart); check `whilst events --levels` for the state right now. If the service restarts during a wait, the new run is read from its first event (with `--level` the states are checked again). If it stops and does not return, `wait` prints a notice and keeps waiting until its timeout.

## Uninstall

```sh
whilst uninstall       # stops and removes the user service
rm ~/.local/bin/whilst # or wherever the binary is
```

Config and state stay behind in `~/.config/whilst` and `~/.local/state/whilst`. Remove them too for a full cleanup.

## Files

| Path | What |
|---|---|
| `~/.config/whilst/config.toml` | config (`$WHILST_CONFIG` or `--config` override) |
| `~/.local/state/whilst/state.json` | fact values and change times, rule state, units whilst started, temporary rules |

State lets `since()` and rule state survive a restart of whilst, so enter actions do not re-run. After a reboot, remembered values are treated as unconfirmed guesses: what changed while the machine was off was not observed, so it does not count as a change. Rule state and unit ownership are dropped after a reboot (the reboot undid what enter actions did and stopped the units), so rules start fresh and enter actions run again. State facts and temporary rules are kept across reboots.

## Sharing facts with other applications

An engine can publish facts and rule match states for others to read. Both the session bus and the system bus are supported and tested: whilst itself exports on the session bus, and another application can serve its exports on either (`share.Address.Bus` is `session`, the default, or `system`). In the exporting config, list what to share:

```toml
export = ["on_battery", "rule:presenting"]
```

In another application that embeds the engine, and in whilst itself, read it as an import fact (see CONFIG.md of the whilst engine for the config language):

```toml
[import.whilst]
facts = { on_battery = "bool" }

# or one fact, under another name, with a transform:
[fact.battery]
import = { from = "whilst", fact = "on_battery" }
type = "bool"
```

`from = "whilst"` means a running whilst (`io.github.PeterSR.Whilst`). Another application names its exporters in its own table of bus names, object paths and interfaces. While the exporter is not running, the fact has no value (status shows `whilst is not running`). When it starts, its values arrive with their original change times. A fact the exporter does not export has no value either (`whilst does not export x`), and neither does one it exports but does not know yet (`whilst has no value for x`); a whilst that is too old to share facts shows `whilst is too old to share facts` and is asked again only when it restarts. An event fact (`event = true`) counts the occurrences the exporter reports as they happen; the value that was there when the importer connected, and values read again after a reload or a reconnect, are not occurrences. Of a plain export, only a change from one known value to a different one counts; a value that appears after the exporter restarted or started to export it, and a change of only the change time or of whether the value is a guess, do not; nor does a guess replaced by its first real reading, nor a number that only changed kind (80 and 80.0 are the same). A real change that lands while the importer is reloading its sources is taken as a snapshot, not an occurrence. An exported event fact that has not occurred yet shows `has not occurred yet`. Everything one signal changes is evaluated together, so a rule never sees some of the changed facts without the others.

`whilst status` lists what is exported and where each import comes from, and `whilst status --json` has an `exports` list besides the facts (each import fact's `source` says whether its exporter is running).

To read the exports by hand:

```
busctl --user call io.github.PeterSR.Whilst /io/github/PeterSR/Whilst io.github.PeterSR.Whilst1 Exports
busctl --user monitor io.github.PeterSR.Whilst
```

Each value is a JSON record with a kind tag per value, so integers and doubles stay apart (see the `share` package of the whilst engine). Rules are exported as `rule:NAME`, a bool.

The package `systemd/share` does both halves for other applications: `share.NewExporter(conn, path, iface)` serves `Exports` and the signals under the application's own bus name (feed it from `engine.Deps.OnExport` and `OnOccurrence`; it never blocks the engine), and `share.NewImporter(hub, map[string]share.Address{...})` builds the sources of import facts, with one subscription per exporter however many facts read from it. The exporter must be told what the engine exports: call `Exporter.Reset(engine.Exports())` before the engine runs and again after each reload (on the engine goroutine, with `Do`), and set `hub.SetBatch(engine.Batch)` on the importing hub.

## D-Bus API

The engine owns `io.github.PeterSR.Whilst` on the session bus, object `/io/github/PeterSR/Whilst`, interface `io.github.PeterSR.Whilst1`, with methods `Status() -> s` (JSON, with an `exports` list), `Ensure(s spec) -> s` (JSON `{"id": ..., "problems": [...]}`; the rule is applied before the reply), `Release(s id) -> i`, `Reload() -> s`, and for sharing:

- `Exports() -> a{ss}`: fact name (or `rule:NAME`) to its JSON, as of the changes sent so far. A name that is not exported is missing, and every configured export is listed from the start, a fact that is exported but has no value (yet) with `"has": false`.
- signal `ExportsChanged(a{ss})`: only the entries that changed since the last signal. A name that a reload stopped exporting is sent with an empty string, and is missing from `Exports()` from then on.
- signal `Occurred(s name, s json)`: each occurrence of an exported event fact, in order.

and for the event log (package `systemd/eventsvc`, client methods in `systemd/ipc`):

- `Events(s since, s filter, u limit) -> s`: JSON `{"run", "events", "next", "gap", "more"}`. `since` is `RUN:SEQ` (events after it), `""` (everything kept) or `@UNIXMS`. `filter` is a JSON list of selectors `{"kind": GLOB, "name": NAME, "state": STATE}`, ORed, or `""` for all. `limit` 0 means 500. The log keeps the last 1000 events of this process run in memory.
- `Levels() -> s`: JSON `{"run", "cursor", "levels": [{kind, name, id, state, since, detail}]}`, the engine's current states and the cursor they agree with.
- Errors: while whilst is shutting down, the methods answer the D-Bus error `io.github.PeterSR.Whilst1.Stopping`; other failures use `io.github.PeterSR.Whilst1.Error`.
- signal `Logged(s run, t seq)`: a doorbell with the newest event's position, never the event. Several events can share one doorbell. Subscribe before the first `Levels` or `Events` call, call `Events` from your own `next` on each doorbell, and also every 30 seconds in case one is lost.

## Architecture

The rule engine is its own module, [whilst](https://github.com/PeterSR/whilst), which this repository builds on:

- [whilst](https://github.com/PeterSR/whilst) is the rule engine without any platform: facts, rules (`while`, `hold`, `linger`, priorities), outputs and actions as interfaces, CEL expressions, config loading and the state file. It knows `expr` and `state` facts and the `set` action itself. It imports nothing from D-Bus or systemd, which a test checks, and other applications can build on it.
- `systemd/` is the Linux application: the D-Bus connections, the `dbus`, `dbus_signal`, `unit`, `command` and `file` fact kinds with their triggers, the `inhibit` and `units` outputs, the `notify`, `command` and `dbus_call` actions, the D-Bus API and the config watcher. It registers its fact kinds, action kinds and the presets with the engine.
- `cmd/whilst` is the binary, and `presets/` holds the preset files it embeds.

## License

MIT
