# Adding a HyperOS compatibility profile

A profile describes the Java methods a **specific app build** exposes, not
every app on a HyperOS release. [HookEntry.java](../android/src/io/github/huali/micloud2onedrive/HookEntry.java)
selects the package; [ProfileResolver.java](../android/src/io/github/huali/micloud2onedrive/ProfileResolver.java)
checks classes and signatures with its class loader. A profile ID labels a
match; changing the version string alone does not add support.

## 1. Identify the build

Use your own test device and an APK you are authorized to inspect. Keep the
module disabled for that package during inspection. For example, for Notes:

```sh
pkg=com.miui.notes
adb shell dumpsys package "$pkg" | grep -E 'versionName=|versionCode='
adb shell pm path "$pkg"
```

Record the device codename, HyperOS build, package, version name and code.
The second command lists the base APK and any splits. Copy only the app
binaries you need into a private directory outside the repository. For example,
replace the quoted path below with the path after `package:` from that output:

```sh
adb pull '/path/from/pm/base.apk' ./base.apk
shasum -a 256 ./base.apk
```

Open the base and relevant splits in a local DEX viewer such as JADX. Do not
collect app data, accounts or live traffic. Never inspect or add scopes for
`com.miui.passwords`, `com.xiaomi.finddevice` or `com.xiaomi.account`.

## 2. Compare the contract

Start with the existing resolver and corresponding `*Hooks.java` consumer:

| Package | Resolver | Current reference ID |
| --- | --- | --- |
| `com.miui.cloudbackup` | `resolveCloudBackup` | `houji-cb-1.12.1.6.62.6-v2` |
| `com.miui.cloudservice` | `resolveCloudService` | `houji-cloudservice-1.12.0.10.50-v1` |
| `com.miui.micloudsync` | `resolveMiCloudSync` | `houji-micloudsync-1.12.0.2.10-v1` |
| `com.miui.phrase` | `resolvePhrase` | `houji-phrase-5.7.8-v1` |
| `com.miui.gallery` | `resolveGallery` | `houji-gallery-4.3.1.18-v1` |
| `com.miui.notes` | `resolveNotes` | `houji-notes-2.4.0.9-v1` |
| `com.android.soundrecorder` | `resolveSoundRecorder` | `houji-recorder-7.8.9.3-v1` |

For each required method, compare the declaring class, original binary name
(including `$` for nested types), static/instance status, ordered parameter
types and return type. Check the DEX descriptor rather than trusting renamed
symbols or inferred generics. Confirm how callers use each argument and the
result. For example, Gallery needs thumbnail handling in addition to the
request and file-transfer methods. A matching method name is not enough.

## 3. Add and verify the profile

1. If the complete contract is unchanged, report the tested build rather than
   duplicating the resolver. Otherwise add a distinct candidate in
   `ProfileResolver.java`, using an ID like `<codename>-notes-<version>-v1`.
   Preserve the old candidate and the public shape of the resolver result.
2. Resolve classes with `Class.forName(name, false, cl)` and exact overloads
   with `getDeclaredMethod`. Check expected return types and modifiers before
   returning the complete profile. Keep installation in the hook consumer.
3. Require one unambiguous complete match. Never combine methods from different
   candidates, guess by arity, or attach a partial set. On missing or ambiguous
   contracts, keep the existing `PROFILE_MISMATCH` path with zero hooks.
4. Run the [contributor checks](../CONTRIBUTING.md#checks-and-build). Test the
   old and new matches and a negative fixture with a missing or changed method.
   Verify the negative case installs nothing. On a test device, enable only
   the intended scope, restart the app and confirm the profile ID. Disable the
   scope and restart again if the contract does not match.

In the PR, include the build metadata, APK digest, a concise signature diff,
the selected profile ID, and expected vs. observed results for each case.
Mark untested cases explicitly. Do not upload APKs, decompiled source, raw
logs, screenshots containing personal data or device identifiers.
