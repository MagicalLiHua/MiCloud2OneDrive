// Same-directory atomic publication for Android FUSE and internal storage.
#define _GNU_SOURCE
#include <jni.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <linux/fs.h>
#include <string.h>
#include <sys/syscall.h>
#include <unistd.h>

static int decode(JNIEnv *env, jbyteArray bytes, char *out, size_t cap) {
    if (!bytes) return 0;
    jsize n = (*env)->GetArrayLength(env, bytes);
    if (n <= 0 || (size_t)n >= cap) return 0;
    (*env)->GetByteArrayRegion(env, bytes, 0, n, (jbyte *)out);
    if ((*env)->ExceptionCheck(env) || memchr(out, 0, n)) return 0;
    out[n] = 0;
    return 1;
}

JNIEXPORT jint JNICALL
Java_io_github_huali_micloud2onedrive_LoopbackClient_renameExclusive(
        JNIEnv *env, jclass cls, jbyteArray parent, jbyteArray source, jbyteArray target) {
    (void)cls;
    char dir[PATH_MAX], from[NAME_MAX+1], to[NAME_MAX+1];
    if (!decode(env, parent, dir, sizeof(dir)) || dir[0] != '/' ||
        !decode(env, source, from, sizeof(from)) || strchr(from, '/') ||
        !decode(env, target, to, sizeof(to)) || strchr(to, '/') ||
        strncmp(from, ".m2od-", 6) || !strcmp(to, ".") || !strcmp(to, "..") ||
        !strcmp(from, to)) return -1;
    int fd = open(dir, O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC | O_PATH);
    if (fd < 0) return -1;
    // bionic's wrapper starts at API 30; the module supports API 29.
    long rc = syscall(SYS_renameat2, fd, from, fd, to, RENAME_NOREPLACE);
    int err = errno;
    close(fd);
    return rc == 0 ? 0 : (err == EEXIST ? 1 : -1);
}
