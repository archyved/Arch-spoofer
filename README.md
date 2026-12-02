# Arch Spoofer

By **@archyyvv**

A Windows app to migrate animations (and audio) between **your own** Roblox accounts and groups:
it detects the asset IDs in a project, identifies the owner, downloads and republishes the authorized assets to the destination, and automatically replaces every old ID with the new one.

It is inspired by [Asset-Reuploader](https://github.com/kartFr/Asset-Reuploader) (version 1.7.x, analyzed below) and reproduces its flow, with one design difference: it only uses official authentication (Open Cloud API keys) and only migrates assets whose owner is one of your own credentials.

## Contents

```
ArchReuploader.exe                 app (Go, single executable, no dependencies)
cmd/assetmigrator/                 entry point, window, native Windows dialogs
internal/rbx/                      reader/writer for .rbxl/.rbxm (binary: LZ4 + zstd) and .rbxlx/.rbxmx (XML)
internal/project/                  reference scanning and ID replacement in files
internal/ids/                      extraction/replacement rules (same as the original)
internal/roblox/                   Open Cloud client
internal/migrate/                  engine: resolve, filter, download, publish, history
internal/server/                   local server, UI (web/), Studio plugin (plugin/)
```

## Installation

1. Run `ArchReuploader.exe`. It opens as its own window (Microsoft Edge in app mode, included with Windows 10/11). Closing the window exits the app.
2. **Settings → Install plugin**: copies `ArchReuploader.rbxmx` into `%LOCALAPPDATA%\Roblox\Plugins`. Restart Studio.
3. **Credentials**: enter the API keys (see below) and click **Verify**.

Data and configuration: `%APPDATA%\ArchReuploader\` (`config.json` with DPAPI-encrypted keys, `history.json`, `runs\Output_*.json`, `app.log`).

### API keys (create.roblox.com → Credentials → API Keys)

| Role | Permissions | What for |
|---|---|---|
| Destination (user or group) | Assets API: `asset:read`, `asset:write` | publish the copies |
| Each source (your other accounts/groups) | Legacy Assets: `legacy-asset:manage` (+ `asset:read` recommended) | download the original and identify owner |

For a group, create the key from the group. If destination and source are the same account, a single key with all permissions works.

## Usage

### File mode (.rbxl / .rbxlx / .rbxm / .rbxmx)
1. **Open file…** (native dialog), paste the path, or drag the file into the window.
2. **Migrate authorized** (resolves and migrates) or first **Resolve** to review the table.
3. **Export project…**: writes a fresh copy (`Place (migrated).rbxl`). The original is never modified.

### Studio mode (live)
1. In Studio: **Plugins toolbar → Arch Spoofer → Connect** (it connects automatically if the app is already open).
2. In the app: **Scan Studio** → **Migrate authorized**.
3. Each new ID is applied in Studio as it is published, like the original. It can be undone with Ctrl+Z. **Re-apply IDs** resends them if you reconnected the plugin.
4. Save the place in Studio.

### Table statuses
- **Ready**: the owner is one of your sources; it will be migrated.
- **Migrated** / **Reused**: already has a new ID (reused = it was in the history; it is not uploaded again).
- **Already in destination**: the asset already belongs to the destination; nothing to do.
- **Roblox-owned**: official asset, works everywhere.
- **Unauthorized**: the owner is none of your credentials; it is not migrated.
- **Unknown**: no metadata and no download access.
- Numbers from scripts that turn out not to be assets are hidden (counted separately).

## Analysis of the original (Asset-Reuploader 1.7.x)

Source: repo `bacfr/Asset-Reuploader` (fork of `kartFr/Asset-Reuploader`), plugin `Version.txt` = 1.7.2, CHANGELOG up to 1.4.1.

**Architecture.** Two pieces:
- A Go console executable (`cmd/assetreuploader`): asks for the `.ROBLOSECURITY` cookie and, in recent versions, an Open Cloud API key. It runs an HTTP server on port `38073` (`config.ini`).
- A Studio plugin (`plugin/src`): tabs Animation, Sound, Mesh, Replace, Filter, Themes and Settings.

**Communication.** The plugin does `POST /reupload` with `{ids, placeId, creatorId, isGroup, assetType, defaultPlaceIds, exportJSON, pluginVersion}`. It then polls `GET /` every second: it receives batches `[{oldId,newId}]` and, at the end, `"done"`.

**Re-upload (`internal/app/assets/animation`).**
1. Requests info in batches of 50 from `develop.roblox.com/v1/assets`, with the cookie.
2. Filters: only type 24 (Animation). Discards destination assets and Roblox ones (creator 1). Everything else is re-uploaded, no matter whose it is.
3. Groups by creator. Looks up the creator's games (`games.roblox.com`) and calls `assetdelivery.roblox.com/v2/assets/batch` with the `Roblox-Place-Id` header of those games to get the download URL. CHANGELOG 1.4.1 calls this *spoofing*.
4. Uploads via Open Cloud `POST apis.roblox.com/assets/v1/assets` (`model/x-rbxm`) and polls `operations/{id}` until done.
5. Uses a queue with 420 starts/min and 24 concurrent, retries, global 429 back-off, renames if moderation rejects the name, pause and `Output_*.json` export.

**Replacement (`AssetIdFilter`).**
- Scans `Animation.AnimationId`, `Sound.SoundId`, scripts, `StringValue` and `NumberValue`/`IntValue`. Mesh: `MeshPart`, `SpecialMesh` and `CharacterMesh`.
- Accepts IDs of 7 to 15 digits and picks the longest digit run.
- Replaces with number boundaries (`%f[%d]id%f[%D]`).
- In scripts it uses `ScriptEditorService:UpdateSourceAsync` and needs script injection permission. It requires the place to be published.

**Limitations of the original.** Depends on the cookie (unofficial, fragile, risky). Only works with Studio open: it does not process files. No history between runs and no GUI of its own (console). Mesh and Audio are paid.

## What changes here and why

| Original feature | Here | Reason |
|---|---|---|
| `.ROBLOSECURITY` cookie | Open Cloud API keys only | Official interfaces; the cookie grants full account access. |
| Downloading any creator's animations using place IDs of their games | **Not reproduced.** Only downloads with the owner's key (authorized source) via the official `asset-delivery-api` | That trick evades Roblox's asset permissions. With keys from your own accounts, Roblox validates each access. |
| "Everything that is not the destination" filter | Allow-list of owners (your sources) | Respects asset ownership. |
| Asset info via `develop.roblox.com` (cookie) | `assets/v1/assets/{id}` with your keys + public metadata from `economy.roblox.com` (optional, no auth) | Same data without a cookie. |
| Studio only | Studio **and** `.rbxl`/`.rbxlx` files without opening Studio | Project requirement. |
| Console | Window with a dark UI, table, filters, progress, log | Project requirement. |
| No memory between runs | Persistent history + reuse (no duplicate uploads) + CSV | Project requirement. |
| Mesh (MeshPart) | Not included | Replacing a MeshPart requires recreating it with `AssetService:CreateMeshPartAsync`, and Open Cloud only accepts meshes downloaded from asset delivery. It can be added as a new `Kind`. |
| Port 38073 | 38074 | So both tools can coexist. |

**Official alternative without re-uploading.** Roblox now recommends **Animation Sharing**: from Creator Hub you share the animation with your other account, group or experience and it keeps working without changing IDs. Good for a few assets or to avoid duplicating them. This app is for when you need your own copies on the destination.

## Known limitations
- Animation upload via Open Cloud is recent (2026) and the Assets API is in beta: Roblox may change limits or formats. Errors stay in the table and can be retried with **Migrate authorized**.
- Roblox applies rate limits and moderation to every upload. The app honors `Retry-After`, paces itself (Settings → starts per minute) and tries alternative names if moderation rejects one.
- `asset-delivery-api` only serves assets owned by the **key's owner**. For group assets, use a key created in that group.
- In files, text properties (ContentId/strings) and numbers are replaced. The new `Content` type property (0x22) is left untouched; `AnimationId` and `SoundId` are still ContentId.
- Audio requires a verified account and is subject to Roblox's monthly quota.

## Build from source

Requires Go 1.24+.

```powershell
.\build.ps1          # produces dist\ArchReuploader.exe
go test ./...        # tests: rbxl/rbxlx format, engine against a mock API, server + plugin protocol
```

The format tests use real files from [rbx-test-files](https://github.com/rojo-rbx/rbx-test-files). To use them, clone that repo and set `RBX_TEST_FILES` pointing to it; if missing, those tests are skipped.

License: GPL-3.0. Cites and adapts ideas from Asset-Reuploader, which uses the same license.

---

Credits: **@archyyvv**. Built on the analysis of kartFr's Asset-Reuploader (GPL-3.0).
