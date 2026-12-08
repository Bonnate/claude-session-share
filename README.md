# Claude Session Move (portable, Windows and macOS)

> Unofficial tool. Not affiliated with or endorsed by Anthropic.

The session list in the Claude desktop app (Code tab) is stored separately for each account. This tool lets you pick sessions from a From account and move them to a To account. It runs as a single file, with no installation.

## Build

Binaries are not included in the repository. Install Go (see `app/go.mod` for the version) and run in PowerShell:

```powershell
powershell -ExecutionPolicy Bypass -File app\build.ps1
```

The script deletes and recreates `app\dist`, runs `go vet` and `go test`, cross-compiles for Windows (x64) and macOS (Apple silicon and Intel), writes a macOS `.command` launcher and `USAGE.txt` (short instructions), packs them into `ClaudeSessionMove.zip`, and copies the Windows exe to `ClaudeSessionMove.exe` in the project folder. The last step fails if the app is currently running from that exe.

## Distribution and running

Hand over the one `ClaudeSessionMove.zip`.

- Windows: double-click `ClaudeSessionMove.exe`
- macOS: double-click `ClaudeSessionMove.command`; if blocked, right-click → Open

## Screen

- **From**: the source account and its session list. Check the ones you want. `Search`, `Select all`, and `Only missing in To`.
- **To**: the receiving account (default = the logged-in ★ account) and its session list.
- **`Move →`**: a confirmation dialog appears first (preview of conflicts, in-use sessions and sessions that will be removed). The default is to copy. With `Remove from From` on, From is deleted only after the To copy is verified (backup, then deletion mark).
- **Conflicts**: if any organization folder in To has the same session id with different content (different `cliSessionId` or last activity time), nothing is overwritten or merged. Both sides' title, last activity, transcript id and transcript file (existence, size, modified time) are shown side by side. The default is to import under a new session id (title ends with `(imported)`; copies imported by earlier versions, which used a Korean suffix, are still recognized). `Overwrite` must be chosen per row and is only possible when From is newer; it then replaces every organization copy in To. `Skip` is also available.
- **Sessions in use**: if a session json of the logged-in account changed within the last 10 minutes, it is not overwritten, marked deleted or removed; it is skipped (with the reason shown). The same applies when From is the logged-in account.
- **`Remove from From`**: removed only when every organization folder in To has a copy whose `cliSessionId` matches From. Otherwise From is kept and this is reported.
- **`Move house`**: leaves only the selected sessions in To. The list of sessions to be removed (title, last activity) is shown first, and you must type their count to run it. Sessions active within the last 24 hours are removed only if you check them one by one. If any copy fails or is refused, To is not emptied. Turning it on also turns on `Remove from From` (you can turn that off).
- **`Undo`**: top button. Shows backup runs (`.HHMMSS.removed` / `.replaced` under `backup/<date>/`) by time. Restoring puts the files back and moves the `deleted_` marks made by that run to the trash. Nothing is deleted. If the current file is newer, it is treated as a conflict and handled like the conflicts above (default: import as a new session). Files overwritten by a restore are backed up first.
- **`Name`**: set an account name (email). Emails are found automatically from the app cache and CLI login info.
- **`Delete account`**: moves that account's session folder to the trash. Not available for the logged-in account.
- After moving: if To is the logged-in account, restart the app; otherwise the sessions appear when you log in to that account.

## Rules

- Every action (start, copy, replace, deletion mark, skip, backup, result) is logged to `move.log` with full paths and `cliSessionId`. If the log cannot be written, nothing runs.
- No permanent deletion. Overwritten files, deletion marks and removed sessions are kept in the settings folder under `ClaudeSessionMove/backup/<date>`, and after 3 days are moved to the trash (Windows `C:\TRASH\claude-session-move`, macOS `~/.Trash`).
- Names, log and backup location: Windows `%APPDATA%\ClaudeSessionMove`, macOS `~/Library/Application Support/ClaudeSessionMove`.
- From the app's `config.json` only the current account id line is read, and from IndexedDB only account ids and emails.
- It listens only on 127.0.0.1 and requires a token that changes on every run. It exits 15 seconds after the browser window is closed.

## Running without a window (`--cli`)

The Claude Account Switcher (claude-account-tray) calls this mode when it switches accounts. You can also use it directly.

```
ClaudeSessionMove.exe --cli copy --from <account-uuid> --to <account-uuid> --out <result.json> [--remove-from [--clear-to]] [--on-conflict skip|newer] [--to-org <org-uuid>] [--root <...\claude-code-sessions>] [--config <settings folder>]
ClaudeSessionMove.exe --cli plan ...(same arguments as copy)   # read-only: writes only the plan to --out (not even move.log)
```

- Copies all sessions in From to To. Running it twice copies 0 the second time.
- `--on-conflict skip` (default): all conflicts are skipped (no overwrite, no import).
- `--on-conflict newer`: if From is more recent (lastActivityAt) and the To copy is not in use, every organization copy in To is overwritten (with backup). Otherwise skipped.
- `--remove-from`: same as `Remove from From` in the window (backup, then deletion mark). Removed only when every organization in To has a copy with the same cliSessionId that is as recent as From or newer. Not removed if the CLI ids differ, or if From is newer but could not overwrite.
- Sessions the user deleted in To (`deleted_<id>`) are skipped, not revived. Deletion marks left by this tool while moving (`remove ... why=moved` in `move.log`; older lines are judged by the run's From and time) are ignored if the content is unchanged, and the session is copied again.
- `--clear-to` (move house; requires `--remove-from`): if all copies succeed, only sessions that came from From remain in To and the rest are removed (backup + deletion mark, same as move-house in the window). This flag replaces the typed confirmation count, and sessions used within 24 hours are included (counted separately as `clearedRecent`). Sessions this tool previously moved out of From (it left a `moved` mark in From) count as coming from From and are kept. Sessions in use stay. Nothing is emptied if any copy fails or is refused, or if From has no sessions to move. `--cli plan --clear-to` shows the list that would be removed (`clear`).
- Sessions the user deleted in From (a `deleted_<id>` not written by the tool, dated after the session's last activity) are neither copied nor removed in any mode.
- If the To account has no organization folder at all: with `--to-org`, only `To\<org-uuid>` is created; without it, the run fails (no organization id is guessed).
- Without `--root`, it searches the same way as the window but picks the location containing the From account folder. With `--config`, the log and backups go to that folder (default `%APPDATA%\ClaudeSessionMove`).
- Results (`ok`, `error`, `moved`, `skipped`, `removed`, `errors`, `notes`) go to the `--out` JSON, details to `move.log`. Exit code 1 on a fatal error, 2 on an argument error.

To look up account emails only (`--cli names`, read-only):

```
ClaudeSessionMove.exe --cli names [--root <...\claude-code-sessions>] [--config <settings folder>] --out <names.json>
```

- Returns, in `names`, the `uuid → email` pairs found in `oauthAccount` of `~/.claude.json` and in the app's IndexedDB cache. `accounts.json` is not used.
- With `--root`, only that data folder is checked (the sessions folder need not exist yet); without it, all folders found.

## Development

Source is in `app/` (Go, standard library only). `app/build.ps1` runs vet and tests, makes the three builds and the zip.

## More tools

- [Web Pilot](https://github.com/Bonnate/web-pilot): let AI coding agents use your own logged-in Chrome (MCP + extension)
- [Claude Account Switcher](https://github.com/Bonnate/claude-account-tray): switch Claude desktop and Claude Code accounts from the tray
- [Antigravity Account Manager](https://github.com/Bonnate/antigravity-account-tray): manage Antigravity IDE and CLI accounts
- [Instagram Downloader](https://github.com/Bonnate/instagram-downloader): library, CLI and MCP server
