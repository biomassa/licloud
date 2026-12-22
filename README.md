# licloud

licloud syncs folders of your iCloud Drive with a Linux computer, in two directions. It runs in the
background and shows its status in the tray.

> This software was developed with the assistance of a LLM.

> [!CAUTION]
> **Make a backup before you use licloud.** It writes, renames and deletes files on your computer and
> in your iCloud Drive. A sync tool is not a backup: it can send a deletion or damage to all your
> devices. Keep a tested copy of your files in a place that licloud cannot change.

**Status:** early version. It is tested on one computer, with CachyOS (Arch Linux) and the niri
desktop.

licloud is not an Apple product. This project has no connection with Apple.

| Folders | Activity |
|---|---|
| ![The Folders page with two synced folders](docs/folders.png) | ![The Activity page with uploads and downloads](docs/activity.png) |

## Functions

- You select the iCloud Drive folders to sync. Each folder can have its own place on your computer.
- licloud syncs edits, new files, renames and deletions. It finds renames, so it does not send the
  files again.
- If a file changes on the two sides, licloud keeps the two versions. The newer version keeps the
  name. The other version gets a name such as `idea (conflict 2026-12-22 1524).md`.
- licloud does not delete files permanently:
  - On your computer, it moves them to the trash.
  - On iCloud, it moves them to Recently Deleted.
- licloud asks you before it:
  - deletes more than 10 files in one sync, or all the files of a folder;
  - syncs a file larger than 500 MB.
- Local changes sync after a few seconds. licloud checks iCloud for changes from other devices every
  2 minutes. You can change this interval. It checks folders with hundreds of subfolders less often,
  because iCloud is slow to list them.
- It uses few resources: approximately 25 MB of memory. The window is a separate program that uses
  memory only while it is open.

### Ardia browser

licloud can sync the `Ardia Sync` folder of the [Ardia](https://ardia.dev) browser. While Ardia is
open, licloud checks this folder every 30 seconds. Ardia often replaces its files, so for this folder
licloud asks about deletions only if all the files would go. In Ardia, select the local copy of the folder as
the sync folder.

## Requirements

- Linux with GTK 4 and libadwaita.
- A desktop or bar that shows tray icons (StatusNotifierItem).
- A keyring that supports the Secret Service, for example gnome-keyring, KWallet or KeePassXC.
- An Apple ID with iCloud Drive and two-factor authentication on.
- Access iCloud Data on the Web must be on. On an iPhone, go to Settings > your name > iCloud.
- licloud is not tested with Advanced Data Protection.

## Install

On Arch Linux and distributions based on it:

```
git clone https://github.com/biomassa/licloud
cd licloud/packaging
makepkg -si
```

There are no packages for other distributions.

## Set up

1. Open licloud from the application menu.
2. Type your Apple ID and password.
3. Type the code from your iPhone, iPad or Mac. To get a code by SMS, select Text me a code instead.
4. Select the folders to sync.
5. Select where to keep them. The default is `~/iCloud`.
6. Select Start syncing.

To start licloud when you log in, turn on Start at login in Settings.

If the local folder already has files, licloud compares them with the files on iCloud. It records equal
files as synced. If two files are different, it keeps the two versions.

Do not use a different sync tool on the same folder.

## Files that do not sync

- Temporary files: `*.swp`, `*.tmp`, `*.part`, `*.crdownload`, `~$*`, `.DS_Store` and similar files.
- Symbolic links.
- Mac document bundles, for example some Pages and Keynote files. iCloud stores them as folders.
- Names that Apple devices cannot keep in one folder, for example `Notes.txt` and `notes.txt`.
- The folders of apps, for example Obsidian. For Obsidian, use
  [iCloud Drive Sync](https://github.com/biomassa/obsidian-icloud-drive-sync).

The Folders page shows files that licloud could not sync.

## Security

- licloud uses your password one time, to sign in. It does not keep the password.
- It keeps the session in your keyring. Without a keyring, it does not save the session.
- It does not try to sign in again after a failure, because Apple can lock an Apple ID after some
  failed sign-ins.
- It connects only to servers of Apple. It does not send telemetry.
- These files are on your computer. They contain your Apple ID address, settings and file names, but no
  passwords or tokens:
  - `~/.config/licloud/config.json`
  - `~/.local/state/licloud/state.db`

## Limits

- **Unofficial interface.** iCloud Drive has no public API for Linux. licloud uses the private
  interface of icloud.com. Apple can change it at any time, and licloud can then stop working.
- **Short period without a lock.** Before licloud replaces a file on iCloud, it makes sure that no other
  device changed it. The replacement follows approximately 1 second later. An edit on a different
  device in that second can be lost.
- **New sign-in.** Apple can end the session. licloud then stops the sync and asks you to sign in.

## Build and test

You need Go 1.27 or newer.

```
go build ./cmd/licloud ./cmd/licloud-window   # checks that everything compiles
go test -tags fake ./...                      # runs the tests, without an Apple ID
```

The `fake` tag replaces Apple with a simulated iCloud.

## License

MIT. Refer to [LICENSE](LICENSE). The iCloud client is based on code from pyicloud. Its MIT license is in
[LICENSE.pyicloud](LICENSE.pyicloud).

You use licloud at your own risk. The author is not liable for lost or damaged data, or for a locked
Apple ID.
