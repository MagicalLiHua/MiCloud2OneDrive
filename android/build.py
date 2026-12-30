#!/usr/bin/env python3
"""Reproducible dependency-light build for MiCloud2OneDrive LSPosed module (no Gradle)."""
import hashlib
import argparse
import os
import subprocess
import zipfile
import shutil
import xml.etree.ElementTree as ET
from pathlib import Path

ROOT = Path(__file__).resolve().parent
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--unsigned', action='store_true',
                    help='write an aligned APK without creating or loading a signing keystore')
args = parser.parse_args()

SDK = Path(os.environ.get('ANDROID_SDK_ROOT', str(Path.home() / 'Library/Android/sdk')))
JAVA_HOME = Path(os.environ.get('JAVA_HOME', '/opt/homebrew/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home'))
if not (JAVA_HOME / 'bin/javac').is_file():
    JAVA_HOME = Path('/opt/homebrew/opt/openjdk@21')
TOOLS = SDK / 'build-tools/35.0.0'
ANDROID = SDK / 'platforms/android-35/android.jar'
XPOSED_API = Path(os.environ.get('M2OD_XPOSED_API', str(ROOT / 'libs/xposed-api-82.jar')))
assert ANDROID.is_file(), f'missing {ANDROID}'
assert XPOSED_API.is_file(), f'missing {XPOSED_API}; set M2OD_XPOSED_API to xposed-api-82.jar'

OUT = ROOT / 'build'
CLASSES = OUT / 'classes'
if OUT.exists():
    shutil.rmtree(OUT)
CLASSES.mkdir(parents=True)

ver = ET.parse(ROOT / 'AndroidManifest.xml').getroot().get('{http://schemas.android.com/apk/res/android}versionName')
env = dict(os.environ, JAVA_HOME=str(JAVA_HOME))

def run(args):
    subprocess.run([str(a) for a in args], cwd=ROOT, env=env, check=True)

# The pilot phone is arm64-only. Keep the JNI publisher inside the signed
# APK, uncompressed and page-aligned for the module classloader.
ndk = Path(os.environ.get("ANDROID_NDK_HOME", SDK / "ndk/28.2.13676358"))
compilers = sorted(ndk.glob("toolchains/llvm/prebuilt/*/bin/aarch64-linux-android29-clang"))
if len(compilers) != 1:
    raise RuntimeError("Set ANDROID_NDK_HOME to the host NDK directory")
publisher = OUT / "libm2od_publish.so"
run([compilers[0], '-std=c11', '-O2', '-Wall', '-Wextra', '-Werror', '-fPIC',
     '-fvisibility=hidden', '-shared', '-Wl,-z,max-page-size=16384,-z,relro,-z,now,--no-undefined',
     '-Wl,-soname,libm2od_publish.so', ROOT / 'src/publish.c', '-o', publisher])

# Generate R for the native settings activity, including night and vector resources.
run([TOOLS / 'aapt2', 'compile', '--dir', ROOT / 'res', '-o', OUT / 'resources.zip'])
run([TOOLS / 'aapt2', 'link', '-I', ANDROID, '--manifest', ROOT / 'AndroidManifest.xml',
     '--auto-add-overlay', '--java', OUT / 'gen', '-o', OUT / 'unsigned.apk', OUT / 'resources.zip'])

sources = sorted((ROOT / 'src').rglob('*.java')) + sorted((OUT / 'gen').rglob('*.java'))
run([JAVA_HOME / 'bin/javac', '--release', '8', '-encoding', 'UTF-8',
     '-cp', f'{ANDROID}:{XPOSED_API}', '-d', CLASSES, *sources])

classes_jar = OUT / 'classes.jar'
with zipfile.ZipFile(classes_jar, 'w', zipfile.ZIP_DEFLATED) as z:
    for p in sorted(CLASSES.rglob('*.class')):
        z.write(p, p.relative_to(CLASSES))

run([TOOLS / 'd8', '--release', '--min-api', '29', '--lib', ANDROID, '--lib', XPOSED_API, '--output', OUT, classes_jar])
core_bin = ROOT.parent / 'build' / 'libm2od_core.so'
with zipfile.ZipFile(OUT / 'unsigned.apk', 'a', zipfile.ZIP_DEFLATED) as z:
    z.write(OUT / 'classes.dex', 'classes.dex')
    z.write(publisher, 'lib/arm64-v8a/' + publisher.name, compress_type=zipfile.ZIP_STORED)
    if core_bin.is_file():
        z.write(core_bin, 'lib/arm64-v8a/' + core_bin.name, compress_type=zipfile.ZIP_STORED)
    for p in sorted((ROOT / 'assets').rglob('*')):
        if p.is_file():
            z.write(p, 'assets/' + str(p.relative_to(ROOT / 'assets')))

run([TOOLS / 'zipalign', '-f', '-P', '16', '4', OUT / 'unsigned.apk', OUT / 'aligned.apk'])

if args.unsigned:
    apk = OUT / f'micloud2onedrive-{ver}-unsigned.apk'
    shutil.copyfile(OUT / 'aligned.apk', apk)
else:
    # Local dev signing key (never printed); M2OD_SIGNING_DIR lets in-place upgrades reuse an existing keystore.
    key_dir = Path(os.environ['M2OD_SIGNING_DIR']) if os.environ.get('M2OD_SIGNING_DIR') else (ROOT / '.signing')
    key_dir.mkdir(exist_ok=True, mode=0o700)
    ks = key_dir / 'dev.p12'
    pass_file = key_dir / 'dev.pass'
    if not ks.is_file():
        import secrets
        pw = secrets.token_hex(24)
        pass_file.write_text(pw, encoding='utf-8')
        os.chmod(pass_file, 0o600)
        sign_env = dict(env, MC2OD_PASS=pw)
        subprocess.run([
            str(JAVA_HOME / 'bin/keytool'), '-genkeypair',
            '-keystore', str(ks), '-storetype', 'PKCS12',
            '-storepass:env', 'MC2OD_PASS', '-keypass:env', 'MC2OD_PASS',
            '-alias', 'mc2od', '-keyalg', 'RSA', '-keysize', '3072', '-validity', '3650',
            '-dname', 'CN=MiCloud2OneDrive Local Dev'
        ], env=sign_env, check=True)
    else:
        pw = pass_file.read_text(encoding='utf-8').strip()
        sign_env = dict(env, MC2OD_PASS=pw)

    apk = OUT / f'micloud2onedrive-{ver}.apk'
    subprocess.run([
        str(TOOLS / 'apksigner'), 'sign',
        '--ks', str(ks), '--ks-key-alias', 'mc2od',
        '--ks-pass', 'env:MC2OD_PASS', '--key-pass', 'env:MC2OD_PASS',
        '--out', str(apk), str(OUT / 'aligned.apk')
    ], cwd=ROOT, env=sign_env, check=True)
    subprocess.run([str(TOOLS / 'apksigner'), 'verify', '--print-certs', str(apk)], cwd=ROOT, env=env, check=True)
print('APK:', apk)
print('SIZE:', apk.stat().st_size)
print('SHA256:', hashlib.sha256(apk.read_bytes()).hexdigest())
