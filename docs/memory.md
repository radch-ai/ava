# Memory

Configure long-term memory under **Plugins → Memory**.

## Quick start

1. Open **Plugins → Memory**.
2. Select **Off**, **External HTTP**, or **Local runtime**.
3. Enter the settings for that mode.
4. Select **Test connection** to check the draft without saving it.
5. Select **Save**.

Save checks an enabled mode again before storing it. If that check fails, the
previous configuration and API key remain unchanged.

## Choose a mode

- **Off** — stop automatic memory work. Saving Off stops an ava-owned Local
  runtime and clears the saved setup and External API key. Stored memories
  and Local data are not deleted.
- **External HTTP** — use Hindsight Cloud or a Hindsight server you run.
  That server keeps its own model configuration and data.
- **Local runtime** — let ava install, start, stop, and update Hindsight on
  this machine. The Memory model is separate from the agents' chat models.

## External HTTP

1. Enter the Hindsight **Base URL**.
2. Enter an API key if the server requires one.
3. Test the connection, then Save.

The API key is encrypted and never shown again. After saving, the field shows
`Stored — leave blank to keep`.

- Leave the key blank to reuse it for the same server.
- Enter a replacement key to overwrite the stored one.
- Changing the server or mode does not reuse the old key.
- A server that allows keyless access does not need a key.
- Select the trash icon, then confirm, to delete only the stored key. This
  happens immediately without a connection test or Save; unsaved page edits
  remain unchanged.

## Local runtime

1. Enter a **Runtime path**.
2. For a new installation, select **Install if missing**.
3. Select the **Memory model** used for fact extraction and `reflect`.
4. Test the connection, then Save.

The runtime path can point to an existing Hindsight installation or a new
dedicated directory. ava never installs into an unrelated non-empty
directory.

The first installation can take a while and needs network access and disk
space. Starting ava later starts the saved runtime in the background, but
never installs or updates it.

### Update a Local runtime

Update controls appear only for a Local runtime that ava installed.

1. Select **Check for updates**.
2. If an approved update is available, select **Update to VERSION**.
3. Keep ava open until the update finishes.

ava keeps the previous version until the new one passes its connection
check. A failed update restores the previous version and Local data.

Install, Test, Save, and update operations can take up to 45 minutes.

## What Memory saves

ava uses shared user memory and private memory for each agent. A successful
chat turn is queued for both.

- Before a prompt, relevant memories are added as context for that request.
- After a successful turn, ava saves the original user message and final
  answer. Failed and stopped turns are not saved.
- Tool activity and internal reasoning are not saved.
- Saving happens in the background, so a new fact is not searchable
  immediately.
- Off pauses pending saves and keeps existing memories. Activity while Off
  is not learned later.
- ava does not import older conversations.

Memory-enabled agents can also use:

- `recall` to search saved memories;
- `reflect` to reason over them and return a cited answer;
- `retain` to save one explicit fact for later requests.

## Data locations

`AVA_DATA_DIR` defaults to
`${XDG_DATA_HOME:-$HOME/.local/share}/ava`.

- Default Local installation: `<dataDir>/runtimes/hindsight`
- Local Hindsight data: `<dataDir>/memory/hindsight/`

A custom Local installation lives at its configured path; its Hindsight data
still uses `<dataDir>/memory/hindsight/`.

Updates, Off, and mode changes do not delete Local data. ava currently has no
uninstall or memory-deletion action.

For External HTTP, including Docker, ava stores only the URL and key. You
remain responsible for that server's database, volumes, backups, retention,
and deletion.

## Troubleshooting

- **Connection test fails:** verify the URL, key, server availability, and
  that the server exposes a compatible Hindsight 1.x API.
- **Local runtime is unavailable:** chat and the API continue without
  memory. Check the runtime path and Memory model, then Test and Save again.
- **Automatic installation is unavailable:** ava supports it on Linux and
  macOS for x86-64 and arm64. On other platforms, point ava at an existing
  compatible Hindsight runtime.
- **A previous Local process may remain:** Linux can verify and clean up its
  own crash leftovers. Elsewhere follow the on-screen instruction to confirm
  that no Hindsight process remains before retrying.
- **Windows:** do not run multiple ava processes against the same Local data
  directory.
- **Power loss:** recovery covers process crashes; power-loss durability is
  not guaranteed.
