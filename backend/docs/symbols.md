# Readable crash traces (symbol files)

A release build doesn't say where it crashed in words a person can read. On
Android, R8 renames classes and methods, so a frame looks like
`a.b.c.a(SourceFile:2)`. On iOS, a stripped binary only gives addresses:
`MyApp + 418516`. Crashlytics and Sentry translate those themselves. For a
crash that goes through neither, the backend does it, from the debug file of
the build (FR-45).

## What to upload

One file per build of an app:

| Platform | `kind` | File |
|---|---|---|
| Android | `proguard` | `mapping.txt`, which R8 writes to `app/build/outputs/mapping/<variant>/` |
| Flutter | `dart` | The `.symbols` files `flutter build --obfuscate --split-debug-info=<dir>` writes (`app.android-arm64.symbols`...). Upload one, or zip the files of all processors together |
| iOS | `dsym` | The `.dSYM` bundle of the build, zipped. The DWARF file inside it (`Contents/Resources/DWARF/<binary>`) works too, but it has no binary name, so only frames that carry a symbol are translated, not stripped ones: zip the bundle for those |

```sh
curl -X POST "$BASE/api/v1/apps/$APP_ID/symbols" \
  -H "Authorization: Bearer $TOKEN" \
  -F kind=proguard -F version=2.4.0 -F build=412 \
  -F file=@app/build/outputs/mapping/release/mapping.txt
```

`version` and `build` are the ones the SDK sends in `release`. `build` is
optional: a file uploaded without it is used for every build of the version
that has no file of its own. Uploading again for the same build replaces the
file. The routes are in the [Bruno collection](../bruno) under
"11 Symbol files".

For Flutter, keep the `--split-debug-info` directory of every release: it is
the only way to read a trace from an `--obfuscate` build. A trace is matched
to the file of its processor (`arch:` in the trace header) and, when the
file has one, its build id (`build_id:`; the files for Android have it, the
ones for iOS and macOS don't). With a doubt, no file is used.

A file that can't be read as what `kind` says is refused at upload, so a
wrong file is noticed then and not when a crash comes in. The largest upload
is `symbols.max_upload_mb` (`SEISMO_SYMBOLS_MAX_UPLOAD_MB`, 100 by default).

Files are stored gzipped in `app_symbol_files` and are deleted with the app.

## What happens to a report

When the worker picks up a report, it looks for a file with the report's
platform, version and build. With one, the frames in `crash.stack_trace` are
rewritten before anything else reads them:

- **Android**: `a.b.c.a(SourceFile:2)` becomes
  `com.example.app.ProfileFragment.onResume(ProfileFragment.kt:89)`. A method
  R8 inlined into another gives one frame per method, innermost first, as
  `retrace` does. The exception's class in `crash.type` is translated too.
- **iOS**: `4   MyApp   0x0000000104804e98 MyApp + 418516` becomes
  `4   MyApp   0x0000000104804e98 pay(amount:) (Checkout.swift:42)`.
- **Flutter** (any platform, recognized by the trace itself):
  `#00 abs 0000000119558913 _kDartIsolateSnapshotInstructions+0x39cd3`
  becomes `#0      loadCart (/path/to/lib/main.dart:4:20)`. Functions
  inlined into one another give one frame each, innermost first, and the
  frames are numbered again. The SDK, the engine and Flutter's own
  packages are written as `dart:` and `package:` URIs, so they stay apart
  from the app's code. The header and the `<asynchronous suspension>` lines
  stay. The result matches `flutter symbolize`.

Frames of the system and of libraries the file doesn't cover stay as they
are. So do reports with no file for their build, and reports from other
platforms.

Routing rules, the issue and the fingerprint all see the translated trace.
For grouping this matters: a stripped build used to get one issue per build
for the same bug, because offsets mean nothing in another build (see
[worker.md](worker.md)). With its symbol file, a build is grouped on function
names like any other, across builds.

A missing file, or one that fails to load, never stops a report: the issue
is opened with the trace the SDK sent.

## Limits

- The iOS binary is matched by name and the build by version, not by the
  UUID of the binary, which the SDK doesn't send. Uploading the dSYM of
  another build under the same version gives wrong lines.
- iOS function names come from the debug information as they are, so a
  Swift method shows as `pay(amount:)`, without its type. Code inlined by
  the compiler is reported under the function it was inlined into.
- The app's own files keep the path the symbols file has, from the machine
  that built it. Dart folds identical functions into one in a release
  build, so two functions with the same code can come out under one name:
  that is in the build, not in the translation.
- The last few parsed files are kept in memory. A large mapping file or
  dSYM costs a few seconds and its size in memory the first time a report
  of its build comes in.

## Still to do

- Try a Flutter release build of Android and iOS. The Dart translation was
  checked on a macOS build, whose symbols file has no build id, so that
  check is only tested on made-up values.
- Run a Flutter app through the whole path, from the SDK to an issue on a
  real tracker.
- Measure the Dart line lookup on a large app: each frame scans the line
  program of its unit.
- Check the dSYM reader for the race the Dart reader had: parsed files are
  shared by the reports of a build, and `debug/dwarf` isn't safe for that.
- Send the binary's UUID from the iOS SDK and match dSYMs on it, not on the
  version.
- An upload key for CI, so a release pipeline can upload without an owner
  token.
- Minor findings of the review of the R8 and dSYM readers: the size limit
  is checked on the body and not on the file, ownership is checked after the
  file is read, a line is invented when none of the mapping's ranges holds
  it, `Caused by:` lines stay obfuscated, and the parsed-file cache is FIFO
  and can hold a replaced file.

