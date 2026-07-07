# violentmonkey_script_recover

Recover userscripts from a disabled or inaccessible Violentmonkey extension database in Chromium-based browsers.

This tool reads Violentmonkey's LevelDB storage, extracts script contents, and writes each script to a `.user.js` file in a local output folder.

## Simple Mode (Recommended)

Simple mode is the default and easiest way to use this tool.

Run with no parameters:

Windows:

```powershell
.\violentmonkey-script-exporter.exe
```

Linux/macOS:

```bash
./violentmonkey-script-exporter
```

What happens:

1. The tool shows a startup banner with title and version.
2. Press `s` to start scanning (or any other key to exit).
3. It runs a standard scan and shows found Violentmonkey storage locations.
4. Choose a location number to export scripts, or press `a` to save/export all listed locations.
5. After export, it returns to the same menu so you can export from further databases.

### Scan Modes in Simple Mode

- Standard scan: fast scan in common browser profile locations (~5 seconds).
- Medium scan (`m`): scans your local AppData directory recursively (~30 seconds).
- Full scan (`f`): scans all local fixed disks only (could take hours).
- Save all (`a`): when locations are listed, exports from every listed location in sequence.

Linux/macOS notes:

- Standard scan checks common profile locations under your home directory (~5 seconds).
- Medium scan (`m`) searches from your home directory recursively (~30 seconds).
- Full scan (`f`) searches all local fixed disks (could take hours).

## Parameters (Manual Mode)

You can run directly with flags when you already know the location.

Windows:

```powershell
.\violentmonkey-script-exporter.exe -db "<path>" [-out "<folder>"]
```

Linux/macOS:

```bash
./violentmonkey-script-exporter -db "<path>" [-out "<folder>"]
```

### `-db`

Required in manual mode.

Accepted values:

- Direct LevelDB folder path.
- Browser profile path (tool will also try appending `Local Extension Settings\jinjaccalgkegednnccohejagnlnfdag`).

Example paths:

- Windows (Chrome): `C:\Users\Your_Username\AppData\Local\Google\Chrome\User Data\Default\Local Extension Settings\jinjaccalgkegednnccohejagnlnfdag`
- Linux (Chrome): `~/.config/google-chrome/Default/Local Extension Settings/jinjaccalgkegednnccohejagnlnfdag`
- macOS (Chrome): `~/Library/Application Support/Google/Chrome/Default/Local Extension Settings/jinjaccalgkegednnccohejagnlnfdag`

### `-out`

Optional output folder for exported `.user.js` files.

Default: `scripts`

### `-version`

Prints tool version and exits.

Windows:

```powershell
.\violentmonkey-script-exporter.exe -version
```

Linux/macOS:

```bash
./violentmonkey-script-exporter -version
```

## Export Behavior

For each key with prefix `code:`:

1. Script content is decoded (supports raw text, JSON string, or JSON object with `code`).
2. `@name` is parsed from userscript metadata header.
3. Filename is sanitized for safe output.
4. Script is saved as `.user.js`.
5. If filename exists, numeric suffix is appended as ` (1)`, ` (2)`, etc.

## Build

Build directly with Go:

Windows:

```powershell
go build -o builds\violentmonkey-script-exporter.exe .
```

Linux/macOS:

```bash
go build -o builds/violentmonkey-script-exporter .
```

## Credits

- [syndtr/goleveldb](https://github.com/syndtr/goleveldb) - LevelDB read/access library used for opening and iterating the extension database.
- [golang/snappy](https://github.com/golang/snappy) - Compression dependency used by the LevelDB stack.
- [arkantos1482/leveldb-viewer](https://github.com/arkantos1482/leveldb-viewer) - Inspiration for building this automated exporter.

