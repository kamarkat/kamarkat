package emulator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const actorShimCSource = `
#if defined(__linux__)
#define _GNU_SOURCE
#endif
#include <arpa/inet.h>
#include <dirent.h>
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <netinet/in.h>
#include <pthread.h>
#include <spawn.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <sys/time.h>
#include <sys/types.h>
#include <sys/un.h>
#include <sys/xattr.h>
#include <unistd.h>
#if defined(__APPLE__)
#include <copyfile.h>
#include <crt_externs.h>
#include <sqlite3.h>
#include <sys/clonefile.h>
#include <sys/param.h>
#include <sys/mount.h>
#else
#include <sys/statfs.h>
#endif

#if defined(__APPLE__)
#define DYLD_INTERPOSE(_replacement, _replacee) \
	__attribute__((used)) static struct { \
		const void *replacement; \
		const void *replacee; \
	} _interpose_##_replacee __attribute__((section("__DATA,__interpose"))) = { \
		(const void *)(unsigned long)&_replacement, \
		(const void *)(unsigned long)&_replacee \
	};
#endif

/* Each cluster path is mapped from its first directory a macOS host lacks (/run, /var/run/secrets), so a process
 * that resolves the path component by component (Node's realpath: lstat("/run") first) finds every ancestor too. */
static const char *const kMappedPrefixes[] = {
	"/data",
	"/workspace",
	"/run",
	"/var/run/secrets",
	"/config",
	"/scratch",
};

static const char *const kBlockedHomeSubdirs[] = {
	"/.aws",
	"/.config/gcloud",
	"/.azure",
	"/.kube",
	"/.ssh",
};

static const char *actor_root(void) {
	const char *r = getenv("KAKT_ACTOR_ROOT");
	return (r && r[0] == '/') ? r : NULL;
}

static int normalize_virtual_path(const char *in, char *norm, size_t sz) {
	if (!in || in[0] != '/') return 0;
	/* Collapse redundant leading slashes such as //data/... */
	while (in[0] == '/' && in[1] == '/') {
		in++;
	}
	if (strlen(in) >= sz) return 0;
	strcpy(norm, in);
	return 1;
}

static int matches_prefix(const char *p, const char *prefix) {
	size_t n = strlen(prefix);
	return strcmp(p, prefix) == 0 || (strncmp(p, prefix, n) == 0 && p[n] == '/');
}

static const char *translate_path(const char *in, char *buf, size_t sz) {
	char norm[PATH_MAX];
	const char *root = actor_root();
	if (!root || !normalize_virtual_path(in, norm, sizeof(norm))) {
		return in;
	}
	/* Also map macOS /private/var/run/secrets/... if resolved via /var -> private/var */
	const char *cand = norm;
	if (strncmp(norm, "/private/var/run/secrets", 24) == 0 &&
	    (norm[24] == '\0' || norm[24] == '/')) {
		cand = norm + 8; /* strip "/private" -> "/var/run/secrets..." */
	}
	for (size_t i = 0; i < sizeof(kMappedPrefixes) / sizeof(kMappedPrefixes[0]); i++) {
		if (matches_prefix(cand, kMappedPrefixes[i])) {
			int n = snprintf(buf, sz, "%s%s", root, cand);
			if (n > 0 && (size_t)n < sz) {
				return buf;
			}
			return in;
		}
	}
	const char *host_home = getenv("KAKT_HOST_HOME");
	if (host_home && host_home[0] == '/') {
		size_t hlen = strlen(host_home);
		while (hlen > 1 && host_home[hlen - 1] == '/') hlen--;
		if (strncmp(cand, host_home, hlen) == 0 && (cand[hlen] == '/' || cand[hlen] == '\0')) {
			const char *rel = cand + hlen;
			for (size_t i = 0; i < sizeof(kBlockedHomeSubdirs) / sizeof(kBlockedHomeSubdirs[0]); i++) {
				if (matches_prefix(rel, kBlockedHomeSubdirs[i])) {
					int n = snprintf(buf, sz, "%s/.blocked-host-cred", root);
					if (n > 0 && (size_t)n < sz) {
						return buf;
					}
				}
			}
		}
	}
	return in;
}

static ssize_t untranslate_path(const char *in, char *out, size_t sz) {
	const char *root = actor_root();
	if (!root || !in) return -1;
	size_t rlen = strlen(root);
	if (strncmp(in, root, rlen) != 0) return -1;
	const char *rest = in + rlen;
	for (size_t i = 0; i < sizeof(kMappedPrefixes) / sizeof(kMappedPrefixes[0]); i++) {
		if (matches_prefix(rest, kMappedPrefixes[i])) {
			size_t len = strlen(rest);
			if (len >= sz) len = sz - 1;
			memcpy(out, rest, len);
			out[len] = '\0';
			return (ssize_t)len;
		}
	}
	return -1;
}

static int env_port(const char *envName) {
	if (!envName) return 0;
	const char *val = getenv(envName);
	if (!val || !val[0]) return 0;
	int p = atoi(val);
	if (p <= 0 || p > 65535) return 0;
	return p;
}

static int remap_port(int port, int for_connect) {
	if (for_connect) {
		int cv = env_port("KAKT_ACTOR_CTRL_VIRTUAL_PORT");
		if (cv > 0 && port == cv) {
			return env_port("KAKT_ACTOR_CTRL_TARGET_PORT");
		}
		if (port == 80) return env_port("KAKT_ACTOR_GRPC_PORT");
		if (port == 8081) return env_port("KAKT_ACTOR_READYZ_PORT");
		if (port == 8080) return env_port("KAKT_ACTOR_HTTP_PORT");
		return 0;
	}
	if (port == 80) return env_port("KAKT_ACTOR_GRPC_PORT");
	if (port == 8081) return env_port("KAKT_ACTOR_READYZ_PORT");
	if (port == 8080) return env_port("KAKT_ACTOR_HTTP_PORT");
	return 0;
}

/*
 * A private port space per Actor, as a network namespace gives one. A listener on a
 * port the platform does not publish (80, 8080, 8081) is bound to a free loopback
 * port of the host instead, recorded at $KAKT_ACTOR_ROOT/run/kakt/ports/<port>.
 * A loopback connect from any process of the same Actor to that port reaches the
 * recorded one; a port with no record is the host's own service, left unchanged.
 */
/*
 * A unix socket inside the Actor's file system, at its host path: a short file in the Actor's socket directory
 * ($KAKT_ACTOR_SOCKET_DIR), named by a hash of the virtual path, so a listener and every client of the same virtual
 * path meet at one host socket, and its length stays within sun_path (104 bytes on macOS) however deep the Actor's
 * root is. A path outside the Actor's file system is the host's own, left unchanged.
 */
static int actor_socket_path(const char *virtual_path, char *out, size_t n) {
	const char *dir = getenv("KAKT_ACTOR_SOCKET_DIR");
	char buf[PATH_MAX];
	if (!dir || dir[0] != '/' || !virtual_path || virtual_path[0] != '/') return 0;
	if (translate_path(virtual_path, buf, sizeof(buf)) == virtual_path) return 0;
	uint64_t h = 1469598103934665603ULL;
	for (const unsigned char *p = (const unsigned char *)virtual_path; *p; p++) {
		h ^= *p;
		h *= 1099511628211ULL;
	}
	int len = snprintf(out, n, "%s/%016llx.sock", dir, (unsigned long long)h);
	return len > 0 && (size_t)len < n;
}

/* The host ports kakt assigned this Actor: bound as they are, never made private. */
static int assigned_host_port(int port) {
	static const char *names[] = {"KAKT_ACTOR_GRPC_PORT", "KAKT_ACTOR_HTTP_PORT", "KAKT_ACTOR_READYZ_PORT", "KAKT_ACTOR_CTRL_TARGET_PORT"};
	for (size_t i = 0; i < sizeof(names) / sizeof(names[0]); i++) {
		if (port > 0 && env_port(names[i]) == port) return 1;
	}
	return 0;
}

static int private_port_path(int port, char *buf, size_t n) {
	const char *root = getenv("KAKT_ACTOR_ROOT");
	if (!root || !root[0] || port <= 0) return 0;
	return snprintf(buf, n, "%s/run/kakt/ports/%d", root, port) < (int)n;
}

static int private_port_lookup(int port) {
	char path[PATH_MAX];
	if (!private_port_path(port, path, sizeof(path))) return 0;
	int fd = open(path, O_RDONLY);
	if (fd < 0) return 0;
	char num[16] = {0};
	ssize_t got = read(fd, num, sizeof(num) - 1);
	close(fd);
	if (got <= 0) return 0;
	int p = atoi(num);
	return (p > 0 && p <= 65535) ? p : 0;
}

static void private_port_record(int port, int real) {
	char path[PATH_MAX], dir[PATH_MAX], tmp[PATH_MAX];
	const char *root = getenv("KAKT_ACTOR_ROOT");
	if (!root || !root[0] || !private_port_path(port, path, sizeof(path))) return;
	snprintf(dir, sizeof(dir), "%s/run", root); mkdir(dir, 0755);
	snprintf(dir, sizeof(dir), "%s/run/kakt", root); mkdir(dir, 0755);
	snprintf(dir, sizeof(dir), "%s/run/kakt/ports", root); mkdir(dir, 0755);
	snprintf(tmp, sizeof(tmp), "%s.%d.tmp", path, (int)getpid());
	int fd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC, 0644);
	if (fd < 0) return;
	char num[16];
	int len = snprintf(num, sizeof(num), "%d", real);
	if (write(fd, num, (size_t)len) != len) { close(fd); unlink(tmp); return; }
	close(fd);
	rename(tmp, path);
}

#if defined(__APPLE__)
#define REAL_CALL(name) name
#else
#define REAL_DECL(ret, name, args) \
	static ret (*real_##name) args = NULL; \
	if (!real_##name) real_##name = dlsym(RTLD_NEXT, #name);
#define REAL_CALL(name) real_##name
#endif

int my_open(const char *path, int oflag, ...) {
	char buf[PATH_MAX];
	const char *tp = translate_path(path, buf, sizeof(buf));
#if !defined(__APPLE__)
	REAL_DECL(int, open, (const char *, int, ...))
#endif
	if (oflag & O_CREAT) {
		va_list ap;
		va_start(ap, oflag);
		mode_t mode = (mode_t)va_arg(ap, int);
		va_end(ap);
		return REAL_CALL(open)(tp, oflag, mode);
	}
	return REAL_CALL(open)(tp, oflag);
}

int my_openat(int fd, const char *path, int oflag, ...) {
	char buf[PATH_MAX];
	const char *tp = translate_path(path, buf, sizeof(buf));
#if !defined(__APPLE__)
	REAL_DECL(int, openat, (int, const char *, int, ...))
#endif
	if (oflag & O_CREAT) {
		va_list ap;
		va_start(ap, oflag);
		mode_t mode = (mode_t)va_arg(ap, int);
		va_end(ap);
		return REAL_CALL(openat)(fd, tp, oflag, mode);
	}
	return REAL_CALL(openat)(fd, tp, oflag);
}

FILE *my_fopen(const char *path, const char *mode) {
	char buf[PATH_MAX];
	const char *tp = translate_path(path, buf, sizeof(buf));
#if !defined(__APPLE__)
	REAL_DECL(FILE *, fopen, (const char *, const char *))
#endif
	return REAL_CALL(fopen)(tp, mode);
}

int my_mkdir(const char *path, mode_t mode) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, mkdir, (const char *, mode_t))
#endif
	return REAL_CALL(mkdir)(translate_path(path, buf, sizeof(buf)), mode);
}

int my_mkdirat(int fd, const char *path, mode_t mode) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, mkdirat, (int, const char *, mode_t))
#endif
	return REAL_CALL(mkdirat)(fd, translate_path(path, buf, sizeof(buf)), mode);
}

int my_rmdir(const char *path) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, rmdir, (const char *))
#endif
	return REAL_CALL(rmdir)(translate_path(path, buf, sizeof(buf)));
}

int my_unlink(const char *path) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, unlink, (const char *))
#endif
	return REAL_CALL(unlink)(translate_path(path, buf, sizeof(buf)));
}

int my_unlinkat(int fd, const char *path, int flag) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, unlinkat, (int, const char *, int))
#endif
	return REAL_CALL(unlinkat)(fd, translate_path(path, buf, sizeof(buf)), flag);
}

int my_rename(const char *oldpath, const char *newpath) {
	char b1[PATH_MAX], b2[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, rename, (const char *, const char *))
#endif
	return REAL_CALL(rename)(translate_path(oldpath, b1, sizeof(b1)), translate_path(newpath, b2, sizeof(b2)));
}

int my_renameat(int oldfd, const char *oldpath, int newfd, const char *newpath) {
	char b1[PATH_MAX], b2[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, renameat, (int, const char *, int, const char *))
#endif
	return REAL_CALL(renameat)(oldfd, translate_path(oldpath, b1, sizeof(b1)), newfd, translate_path(newpath, b2, sizeof(b2)));
}

int my_stat(const char *path, struct stat *st) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, stat, (const char *, struct stat *))
#endif
	return REAL_CALL(stat)(translate_path(path, buf, sizeof(buf)), st);
}

int my_lstat(const char *path, struct stat *st) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, lstat, (const char *, struct stat *))
#endif
	return REAL_CALL(lstat)(translate_path(path, buf, sizeof(buf)), st);
}

int my_fstatat(int fd, const char *path, struct stat *st, int flag) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, fstatat, (int, const char *, struct stat *, int))
#endif
	return REAL_CALL(fstatat)(fd, translate_path(path, buf, sizeof(buf)), st, flag);
}

int my_access(const char *path, int amode) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, access, (const char *, int))
#endif
	return REAL_CALL(access)(translate_path(path, buf, sizeof(buf)), amode);
}

int my_faccessat(int fd, const char *path, int amode, int flag) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, faccessat, (int, const char *, int, int))
#endif
	return REAL_CALL(faccessat)(fd, translate_path(path, buf, sizeof(buf)), amode, flag);
}

int my_chmod(const char *path, mode_t mode) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, chmod, (const char *, mode_t))
#endif
	return REAL_CALL(chmod)(translate_path(path, buf, sizeof(buf)), mode);
}

int my_fchmodat(int fd, const char *path, mode_t mode, int flag) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, fchmodat, (int, const char *, mode_t, int))
#endif
	return REAL_CALL(fchmodat)(fd, translate_path(path, buf, sizeof(buf)), mode, flag);
}

int my_truncate(const char *path, off_t length) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, truncate, (const char *, off_t))
#endif
	return REAL_CALL(truncate)(translate_path(path, buf, sizeof(buf)), length);
}

int my_utimensat(int fd, const char *path, const struct timespec times[2], int flag) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, utimensat, (int, const char *, const struct timespec[2], int))
#endif
	const char *tp = path ? translate_path(path, buf, sizeof(buf)) : NULL;
	return REAL_CALL(utimensat)(fd, tp, times, flag);
}

int my_utimes(const char *path, const struct timeval times[2]) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, utimes, (const char *, const struct timeval[2]))
#endif
	return REAL_CALL(utimes)(translate_path(path, buf, sizeof(buf)), times);
}

int my_lutimes(const char *path, const struct timeval times[2]) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, lutimes, (const char *, const struct timeval[2]))
#endif
	return REAL_CALL(lutimes)(translate_path(path, buf, sizeof(buf)), times);
}

int my_chown(const char *path, uid_t owner, gid_t group) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, chown, (const char *, uid_t, gid_t))
#endif
	return REAL_CALL(chown)(translate_path(path, buf, sizeof(buf)), owner, group);
}

int my_lchown(const char *path, uid_t owner, gid_t group) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, lchown, (const char *, uid_t, gid_t))
#endif
	return REAL_CALL(lchown)(translate_path(path, buf, sizeof(buf)), owner, group);
}

int my_fchownat(int fd, const char *path, uid_t owner, gid_t group, int flag) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, fchownat, (int, const char *, uid_t, gid_t, int))
#endif
	return REAL_CALL(fchownat)(fd, translate_path(path, buf, sizeof(buf)), owner, group, flag);
}

long my_pathconf(const char *path, int name) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(long, pathconf, (const char *, int))
#endif
	return REAL_CALL(pathconf)(translate_path(path, buf, sizeof(buf)), name);
}

#if defined(__APPLE__)
static int my_chflags(const char *path, u_int flags) {
	char buf[PATH_MAX];
	return chflags(translate_path(path, buf, sizeof(buf)), flags);
}

static int my_lchflags(const char *path, u_int flags) {
	char buf[PATH_MAX];
	return lchflags(translate_path(path, buf, sizeof(buf)), flags);
}

static ssize_t my_getxattr(const char *path, const char *name, void *value, size_t size, u_int32_t position, int options) {
	char buf[PATH_MAX];
	return getxattr(translate_path(path, buf, sizeof(buf)), name, value, size, position, options);
}

static int my_setxattr(const char *path, const char *name, const void *value, size_t size, u_int32_t position, int options) {
	char buf[PATH_MAX];
	return setxattr(translate_path(path, buf, sizeof(buf)), name, value, size, position, options);
}

static int my_removexattr(const char *path, const char *name, int options) {
	char buf[PATH_MAX];
	return removexattr(translate_path(path, buf, sizeof(buf)), name, options);
}

static ssize_t my_listxattr(const char *path, char *namebuf, size_t size, int options) {
	char buf[PATH_MAX];
	return listxattr(translate_path(path, buf, sizeof(buf)), namebuf, size, options);
}

static int my_copyfile(const char *from, const char *to, copyfile_state_t state, copyfile_flags_t flags) {
	char bfrom[PATH_MAX], bto[PATH_MAX];
	const char *tf = from ? translate_path(from, bfrom, sizeof(bfrom)) : NULL;
	const char *tt = to ? translate_path(to, bto, sizeof(bto)) : NULL;
	return copyfile(tf, tt, state, flags);
}

static int my_clonefile(const char *src, const char *dst, uint32_t flags) {
	char bsrc[PATH_MAX], bdst[PATH_MAX];
	return clonefile(translate_path(src, bsrc, sizeof(bsrc)), translate_path(dst, bdst, sizeof(bdst)), flags);
}

static int my_clonefileat(int src_dirfd, const char *src, int dst_dirfd, const char *dst, uint32_t flags) {
	char bsrc[PATH_MAX], bdst[PATH_MAX];
	return clonefileat(src_dirfd, translate_path(src, bsrc, sizeof(bsrc)), dst_dirfd, translate_path(dst, bdst, sizeof(bdst)), flags);
}
#else
static ssize_t my_getxattr(const char *path, const char *name, void *value, size_t size) {
	char buf[PATH_MAX];
	REAL_DECL(ssize_t, getxattr, (const char *, const char *, void *, size_t))
	return REAL_CALL(getxattr)(translate_path(path, buf, sizeof(buf)), name, value, size);
}
static ssize_t my_lgetxattr(const char *path, const char *name, void *value, size_t size) {
	char buf[PATH_MAX];
	REAL_DECL(ssize_t, lgetxattr, (const char *, const char *, void *, size_t))
	return REAL_CALL(lgetxattr)(translate_path(path, buf, sizeof(buf)), name, value, size);
}
static int my_setxattr(const char *path, const char *name, const void *value, size_t size, int flags) {
	char buf[PATH_MAX];
	REAL_DECL(int, setxattr, (const char *, const char *, const void *, size_t, int))
	return REAL_CALL(setxattr)(translate_path(path, buf, sizeof(buf)), name, value, size, flags);
}
static int my_lsetxattr(const char *path, const char *name, const void *value, size_t size, int flags) {
	char buf[PATH_MAX];
	REAL_DECL(int, lsetxattr, (const char *, const char *, const void *, size_t, int))
	return REAL_CALL(lsetxattr)(translate_path(path, buf, sizeof(buf)), name, value, size, flags);
}
static int my_removexattr(const char *path, const char *name) {
	char buf[PATH_MAX];
	REAL_DECL(int, removexattr, (const char *, const char *))
	return REAL_CALL(removexattr)(translate_path(path, buf, sizeof(buf)), name);
}
static int my_lremovexattr(const char *path, const char *name) {
	char buf[PATH_MAX];
	REAL_DECL(int, lremovexattr, (const char *, const char *))
	return REAL_CALL(lremovexattr)(translate_path(path, buf, sizeof(buf)), name);
}
static ssize_t my_listxattr(const char *path, char *list, size_t size) {
	char buf[PATH_MAX];
	REAL_DECL(ssize_t, listxattr, (const char *, char *, size_t))
	return REAL_CALL(listxattr)(translate_path(path, buf, sizeof(buf)), list, size);
}
static ssize_t my_llistxattr(const char *path, char *list, size_t size) {
	char buf[PATH_MAX];
	REAL_DECL(ssize_t, llistxattr, (const char *, char *, size_t))
	return REAL_CALL(llistxattr)(translate_path(path, buf, sizeof(buf)), list, size);
}
#endif

int my_chdir(const char *path) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, chdir, (const char *))
#endif
	return REAL_CALL(chdir)(translate_path(path, buf, sizeof(buf)));
}

DIR *my_opendir(const char *name) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(DIR *, opendir, (const char *))
#endif
	return REAL_CALL(opendir)(translate_path(name, buf, sizeof(buf)));
}

int my_symlink(const char *target, const char *linkpath) {
	char b1[PATH_MAX], b2[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, symlink, (const char *, const char *))
#endif
	return REAL_CALL(symlink)(translate_path(target, b1, sizeof(b1)), translate_path(linkpath, b2, sizeof(b2)));
}

int my_symlinkat(const char *target, int fd, const char *linkpath) {
	char b1[PATH_MAX], b2[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, symlinkat, (const char *, int, const char *))
#endif
	return REAL_CALL(symlinkat)(translate_path(target, b1, sizeof(b1)), fd, translate_path(linkpath, b2, sizeof(b2)));
}

ssize_t my_readlink(const char *path, char *out, size_t outsz) {
	char buf[PATH_MAX], tmp[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(ssize_t, readlink, (const char *, char *, size_t))
#endif
	ssize_t n = REAL_CALL(readlink)(translate_path(path, buf, sizeof(buf)), tmp, sizeof(tmp) - 1);
	if (n < 0) return n;
	tmp[n] = '\0';
	char virt[PATH_MAX];
	ssize_t vn = untranslate_path(tmp, virt, sizeof(virt));
	const char *src = (vn >= 0) ? virt : tmp;
	ssize_t srclen = (ssize_t)strlen(src);
	ssize_t copy = srclen < (ssize_t)outsz ? srclen : (ssize_t)outsz;
	memcpy(out, src, (size_t)copy);
	return copy;
}

ssize_t my_readlinkat(int fd, const char *path, char *out, size_t outsz) {
	char buf[PATH_MAX], tmp[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(ssize_t, readlinkat, (int, const char *, char *, size_t))
#endif
	ssize_t n = REAL_CALL(readlinkat)(fd, translate_path(path, buf, sizeof(buf)), tmp, sizeof(tmp) - 1);
	if (n < 0) return n;
	tmp[n] = '\0';
	char virt[PATH_MAX];
	ssize_t vn = untranslate_path(tmp, virt, sizeof(virt));
	const char *src = (vn >= 0) ? virt : tmp;
	ssize_t srclen = (ssize_t)strlen(src);
	ssize_t copy = srclen < (ssize_t)outsz ? srclen : (ssize_t)outsz;
	memcpy(out, src, (size_t)copy);
	return copy;
}

// A native module or library loaded by its virtual path (node's require of a .node file under /data) is
// opened at the path it stands for, as every other file is.
void *my_dlopen(const char *path, int mode) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(void *, dlopen, (const char *, int))
#endif
	return REAL_CALL(dlopen)(path ? translate_path(path, buf, sizeof(buf)) : NULL, mode);
}

char *my_realpath(const char *path, char *resolved_path) {
	char buf[PATH_MAX], tmp[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(char *, realpath, (const char *, char *))
#endif
	char *r = REAL_CALL(realpath)(translate_path(path, buf, sizeof(buf)), tmp);
	if (!r) return NULL;
	char virt[PATH_MAX];
	const char *res = (untranslate_path(tmp, virt, sizeof(virt)) >= 0) ? virt : tmp;
	if (resolved_path) {
		strcpy(resolved_path, res);
		return resolved_path;
	}
	return strdup(res);
}

int my_bind(int sockfd, const struct sockaddr *addr, socklen_t addrlen) {
#if !defined(__APPLE__)
	REAL_DECL(int, bind, (int, const struct sockaddr *, socklen_t))
#endif
	if (addr && addr->sa_family == AF_UNIX && addrlen > offsetof(struct sockaddr_un, sun_path)) {
		struct sockaddr_un u;
		memset(&u, 0, sizeof(u));
		memcpy(&u, addr, addrlen < sizeof(u) ? addrlen : sizeof(u));
		char host[sizeof(u.sun_path)];
		if (actor_socket_path(u.sun_path, host, sizeof(host))) {
			strcpy(u.sun_path, host);
			return REAL_CALL(bind)(sockfd, (const struct sockaddr *)&u, (socklen_t)SUN_LEN(&u));
		}
	}
	if (addr && addr->sa_family == AF_INET && addrlen >= sizeof(struct sockaddr_in)) {
		struct sockaddr_in s;
		memcpy(&s, addr, sizeof(s));
		int wanted = ntohs(s.sin_port);
		int mapped = remap_port(wanted, 0);
		if (mapped > 0) {
			s.sin_port = htons((uint16_t)mapped);
			s.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
			return REAL_CALL(bind)(sockfd, (const struct sockaddr *)&s, sizeof(s));
		}
		if (wanted > 0 && !assigned_host_port(wanted) && getenv("KAKT_ACTOR_ROOT")) {
			s.sin_port = 0;
			s.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
			int rc = REAL_CALL(bind)(sockfd, (const struct sockaddr *)&s, sizeof(s));
			if (rc == 0) {
				struct sockaddr_in got; socklen_t gl = sizeof(got);
				if (getsockname(sockfd, (struct sockaddr *)&got, &gl) == 0) private_port_record(wanted, ntohs(got.sin_port));
			}
			return rc;
		}
	} else if (addr && addr->sa_family == AF_INET6 && addrlen >= sizeof(struct sockaddr_in6)) {
		struct sockaddr_in6 s6;
		memcpy(&s6, addr, sizeof(s6));
		int wanted6 = ntohs(s6.sin6_port);
		int mapped = remap_port(wanted6, 0);
		if (mapped > 0) {
			s6.sin6_port = htons((uint16_t)mapped);
			return REAL_CALL(bind)(sockfd, (const struct sockaddr *)&s6, sizeof(s6));
		}
		if (wanted6 > 0 && !assigned_host_port(wanted6) && getenv("KAKT_ACTOR_ROOT")) {
			s6.sin6_port = 0;
			s6.sin6_addr = in6addr_loopback;
			int rc = REAL_CALL(bind)(sockfd, (const struct sockaddr *)&s6, sizeof(s6));
			if (rc == 0) {
				struct sockaddr_in6 got; socklen_t gl = sizeof(got);
				if (getsockname(sockfd, (struct sockaddr *)&got, &gl) == 0) private_port_record(wanted6, ntohs(got.sin6_port));
			}
			return rc;
		}
	}
	return REAL_CALL(bind)(sockfd, addr, addrlen);
}

int my_connect(int sockfd, const struct sockaddr *addr, socklen_t addrlen) {
#if !defined(__APPLE__)
	REAL_DECL(int, connect, (int, const struct sockaddr *, socklen_t))
#endif
	if (addr && addr->sa_family == AF_UNIX && addrlen > offsetof(struct sockaddr_un, sun_path)) {
		struct sockaddr_un u;
		memset(&u, 0, sizeof(u));
		memcpy(&u, addr, addrlen < sizeof(u) ? addrlen : sizeof(u));
		char host[sizeof(u.sun_path)];
		if (actor_socket_path(u.sun_path, host, sizeof(host))) {
			strcpy(u.sun_path, host);
			return REAL_CALL(connect)(sockfd, (const struct sockaddr *)&u, (socklen_t)SUN_LEN(&u));
		}
	}
	if (addr && addr->sa_family == AF_INET && addrlen >= sizeof(struct sockaddr_in)) {
		struct sockaddr_in s;
		memcpy(&s, addr, sizeof(s));
		if (ntohl(s.sin_addr.s_addr) == INADDR_LOOPBACK) {
			int mapped = remap_port(ntohs(s.sin_port), 1);
			if (mapped <= 0) mapped = private_port_lookup(ntohs(s.sin_port));
			if (mapped > 0) {
				s.sin_port = htons((uint16_t)mapped);
				return REAL_CALL(connect)(sockfd, (const struct sockaddr *)&s, sizeof(s));
			}
		}
	} else if (addr && addr->sa_family == AF_INET6 && addrlen >= sizeof(struct sockaddr_in6)) {
		struct sockaddr_in6 s6;
		memcpy(&s6, addr, sizeof(s6));
		if (IN6_IS_ADDR_LOOPBACK(&s6.sin6_addr) || IN6_IS_ADDR_V4MAPPED(&s6.sin6_addr)) {
			int mapped = remap_port(ntohs(s6.sin6_port), 1);
			if (mapped <= 0) mapped = private_port_lookup(ntohs(s6.sin6_port));
			if (mapped > 0) {
				s6.sin6_port = htons((uint16_t)mapped);
				return REAL_CALL(connect)(sockfd, (const struct sockaddr *)&s6, sizeof(s6));
			}
		}
	}
	return REAL_CALL(connect)(sockfd, addr, addrlen);
}

FILE *my_freopen(const char *path, const char *mode, FILE *stream) {
	char buf[PATH_MAX];
	const char *tp = path ? translate_path(path, buf, sizeof(buf)) : NULL;
#if !defined(__APPLE__)
	REAL_DECL(FILE *, freopen, (const char *, const char *, FILE *))
#endif
	return REAL_CALL(freopen)(tp, mode, stream);
}

int my_remove(const char *path) {
	char buf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, remove, (const char *))
#endif
	return REAL_CALL(remove)(translate_path(path, buf, sizeof(buf)));
}

int my_link(const char *oldpath, const char *newpath) {
	char b1[PATH_MAX], b2[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, link, (const char *, const char *))
#endif
	return REAL_CALL(link)(translate_path(oldpath, b1, sizeof(b1)), translate_path(newpath, b2, sizeof(b2)));
}

int my_linkat(int oldfd, const char *oldpath, int newfd, const char *newpath, int flag) {
	char b1[PATH_MAX], b2[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, linkat, (int, const char *, int, const char *, int))
#endif
	return REAL_CALL(linkat)(oldfd, translate_path(oldpath, b1, sizeof(b1)), newfd, translate_path(newpath, b2, sizeof(b2)), flag);
}

char *my_getcwd(char *buf, size_t size) {
	char tmp[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(char *, getcwd, (char *, size_t))
#endif
	if (!REAL_CALL(getcwd)(tmp, sizeof(tmp))) return NULL;
	char virt[PATH_MAX];
	const char *res = (untranslate_path(tmp, virt, sizeof(virt)) >= 0) ? virt : tmp;
	size_t need = strlen(res) + 1;
	if (!buf) {
		size_t alloc = (size == 0) ? need : size;
		if (need > alloc) {
			errno = ERANGE;
			return NULL;
		}
		char *out = (char *)malloc(alloc);
		if (!out) {
			errno = ENOMEM;
			return NULL;
		}
		memcpy(out, res, need);
		return out;
	}
	if (size == 0) {
		errno = EINVAL;
		return NULL;
	}
	if (need > size) {
		errno = ERANGE;
		return NULL;
	}
	memcpy(buf, res, need);
	return buf;
}

int my_statfs(const char *path, struct statfs *buf) {
	char pbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, statfs, (const char *, struct statfs *))
#endif
	return REAL_CALL(statfs)(translate_path(path, pbuf, sizeof(pbuf)), buf);
}

int my_statvfs(const char *path, struct statvfs *buf) {
	char pbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, statvfs, (const char *, struct statvfs *))
#endif
	return REAL_CALL(statvfs)(translate_path(path, pbuf, sizeof(pbuf)), buf);
}

static char *prepare_mktemp_buf(char *tmpl, char *tbuf, size_t sz) {
	const char *tp = translate_path(tmpl, tbuf, sz);
	return (tp != tmpl) ? tbuf : tmpl;
}

static void sync_mktemp_template(char *tmpl, const char *tbuf, int suffixlen) {
	if (!tmpl || !tbuf || tmpl == tbuf) return;
	size_t tlen = strlen(tmpl);
	size_t rlen = strlen(tbuf);
	size_t min_len = (size_t)suffixlen + 6;
	if (suffixlen < 0 || tlen < min_len || rlen < min_len) return;
	memcpy(tmpl + tlen - min_len, tbuf + rlen - min_len, 6);
}

char *my_mkdtemp(char *tmpl) {
	char tbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(char *, mkdtemp, (char *))
#endif
	char *arg = prepare_mktemp_buf(tmpl, tbuf, sizeof(tbuf));
	char *res = REAL_CALL(mkdtemp)(arg);
	if (!res) return NULL;
	if (arg != tmpl) {
		sync_mktemp_template(tmpl, tbuf, 0);
	}
	return tmpl;
}

int my_mkstemp(char *tmpl) {
	char tbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, mkstemp, (char *))
#endif
	char *arg = prepare_mktemp_buf(tmpl, tbuf, sizeof(tbuf));
	int fd = REAL_CALL(mkstemp)(arg);
	if (fd >= 0 && arg != tmpl) {
		sync_mktemp_template(tmpl, tbuf, 0);
	}
	return fd;
}

int my_mkstemps(char *tmpl, int suffixlen) {
	char tbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, mkstemps, (char *, int))
#endif
	char *arg = prepare_mktemp_buf(tmpl, tbuf, sizeof(tbuf));
	int fd = REAL_CALL(mkstemps)(arg, suffixlen);
	if (fd >= 0 && arg != tmpl) {
		sync_mktemp_template(tmpl, tbuf, suffixlen);
	}
	return fd;
}

int my_mkostemp(char *tmpl, int oflags) {
	char tbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, mkostemp, (char *, int))
#endif
	char *arg = prepare_mktemp_buf(tmpl, tbuf, sizeof(tbuf));
	int fd = REAL_CALL(mkostemp)(arg, oflags);
	if (fd >= 0 && arg != tmpl) {
		sync_mktemp_template(tmpl, tbuf, 0);
	}
	return fd;
}

int my_mkostemps(char *tmpl, int suffixlen, int oflags) {
	char tbuf[PATH_MAX];
#if !defined(__APPLE__)
	REAL_DECL(int, mkostemps, (char *, int, int))
#endif
	char *arg = prepare_mktemp_buf(tmpl, tbuf, sizeof(tbuf));
	int fd = REAL_CALL(mkostemps)(arg, suffixlen, oflags);
	if (fd >= 0 && arg != tmpl) {
		sync_mktemp_template(tmpl, tbuf, suffixlen);
	}
	return fd;
}

static char **current_environ(void) {
#if defined(__APPLE__)
	char ***ep = _NSGetEnviron();
	return ep ? *ep : NULL;
#else
	extern char **environ;
	return environ;
#endif
}

static char **build_shim_envp(char *const envp[]) {
	char *const *src = envp ? envp : current_environ();
	static const char *const kPreserveKeys[] = {
#if defined(__APPLE__)
		"DYLD_INSERT_LIBRARIES",
#else
		"LD_PRELOAD",
#endif
		"KAKT_ACTOR_ROOT",
		"KAKT_ACTOR_SOCKET_DIR",
		"KAKT_UNSIP_ROOT",
		"KAKT_ACTOR_GRPC_PORT",
		"KAKT_ACTOR_READYZ_PORT",
		"KAKT_ACTOR_HTTP_PORT",
		"KAKT_ACTOR_CTRL_VIRTUAL_PORT",
		"KAKT_ACTOR_CTRL_TARGET_PORT",
	};
	size_t n = 0;
	if (src) {
		while (src[n]) n++;
	}
	size_t pk_count = sizeof(kPreserveKeys) / sizeof(kPreserveKeys[0]);
	char **out = (char **)calloc(n + pk_count + 1, sizeof(char *));
	if (!out) return (char **)src;
	size_t pos = 0;
	for (size_t i = 0; i < n; i++) {
		out[pos++] = strdup(src[i]);
	}
	for (size_t j = 0; j < pk_count; j++) {
		const char *key = kPreserveKeys[j];
		const char *val = getenv(key);
		if (!val || !val[0]) continue;
		size_t klen = strlen(key);
		int found = 0;
		for (size_t i = 0; i < pos; i++) {
			if (strncmp(out[i], key, klen) == 0 && out[i][klen] == '=') {
				found = 1;
				break;
			}
		}
		if (!found) {
			size_t entry_len = klen + 1 + strlen(val) + 1;
			char *entry = (char *)malloc(entry_len);
			if (entry) {
				snprintf(entry, entry_len, "%s=%s", key, val);
				out[pos++] = entry;
			}
		}
	}
	out[pos] = NULL;
	return out;
}

static void free_strv(char **v) {
	if (!v) return;
	for (size_t i = 0; v[i]; i++) {
		free(v[i]);
	}
	free(v);
}

static const char *rewrite_exec_path(const char *in, char *buf, size_t sz) {
	if (!in || !in[0]) return in;
	char tbuf[PATH_MAX];
	const char *tp = translate_path(in, tbuf, sizeof(tbuf));
#if defined(__APPLE__)
	const char *uroot = getenv("KAKT_UNSIP_ROOT");
	if (uroot && uroot[0] == '/' && tp[0] == '/') {
		const char *rel = tp;
		const char *cltMarker = "/CommandLineTools/usr/";
		const char *found = strstr(tp, cltMarker);
		char mapped[PATH_MAX];
		if (found) {
			const char *sub = found + strlen(cltMarker);
			if (strcmp(sub, "bin/git") == 0 || strncmp(sub, "libexec/git-core/", 17) == 0) {
				snprintf(mapped, sizeof(mapped), "%s/usr/%s", uroot, sub);
				if (access(mapped, X_OK) == 0 && strlen(mapped) < sz) {
					strcpy(buf, mapped);
					return buf;
				}
			}
		}
		int n = snprintf(mapped, sizeof(mapped), "%s%s", uroot, rel);
		if (n > 0 && (size_t)n < sizeof(mapped) && access(mapped, X_OK) == 0 && strlen(mapped) < sz) {
			strcpy(buf, mapped);
			return buf;
		}
	}
#endif
	if (tp != in) {
		size_t len = strlen(tp);
		if (len < sz) {
			strcpy(buf, tp);
			return buf;
		}
	}
	return in;
}

static int resolve_in_search_path(const char *file, const char *search_path, char *out, size_t sz) {
	if (!file || !file[0]) return 0;
	if (strchr(file, '/') != NULL) {
		if (strlen(file) >= sz) return 0;
		strcpy(out, file);
		return 1;
	}
	if (!search_path || !search_path[0]) {
		search_path = "/bin:/usr/bin";
	}
	const char *p = search_path;
	while (*p) {
		const char *colon = strchr(p, ':');
		size_t dlen = colon ? (size_t)(colon - p) : strlen(p);
		char cand[PATH_MAX];
		int n;
		if (dlen == 0) {
			n = snprintf(cand, sizeof(cand), "%s", file);
		} else {
			n = snprintf(cand, sizeof(cand), "%.*s/%s", (int)dlen, p, file);
		}
		if (n > 0 && (size_t)n < sizeof(cand)) {
			char rbuf[PATH_MAX];
			const char *rc = rewrite_exec_path(cand, rbuf, sizeof(rbuf));
			if (access(rc, X_OK) == 0 && strlen(cand) < sz) {
				strcpy(out, cand);
				return 1;
			}
		}
		if (!colon) break;
		p = colon + 1;
	}
	return 0;
}

/* Resolve shebang (#!) interpreters inside the shim so the kernel does not bypass
   unsip-root by directly executing SIP /bin/sh or /usr/bin/env. */
static void prepare_exec_target(
	const char *path,
	char *const argv[],
	char *const envp[],
	char *target_buf,
	size_t target_sz,
	char ***out_argv,
	int *out_free_argv,
	char ***out_envp
) {
	*out_free_argv = 0;
	*out_argv = (char **)argv;
	*out_envp = build_shim_envp(envp);

	const char *rewritten = rewrite_exec_path(path, target_buf, target_sz);
	if (rewritten != target_buf) {
		size_t len = strlen(rewritten);
		if (len >= target_sz) len = target_sz - 1;
		memcpy(target_buf, rewritten, len);
		target_buf[len] = '\0';
	}

	int fd = REAL_CALL(open)(target_buf, O_RDONLY);
	if (fd < 0) return;
	char head[256];
	ssize_t n = read(fd, head, sizeof(head) - 1);
	close(fd);
	if (n < 3 || head[0] != '#' || head[1] != '!') return;
	head[n] = '\0';
	char *eol = strpbrk(head, "\r\n");
	if (eol) *eol = '\0';
	char *p = head + 2;
	while (*p == ' ' || *p == '\t') p++;
	if (!*p) return;

	char *interp = p;
	while (*p && *p != ' ' && *p != '\t') p++;
	char *opt_arg = NULL;
	if (*p) {
		*p++ = '\0';
		while (*p == ' ' || *p == '\t') p++;
		if (*p) {
			/* Trim trailing horizontal whitespace as Darwin kernel does. */
			char *end = p + strlen(p);
			while (end > p && (end[-1] == ' ' || end[-1] == '\t')) {
				*--end = '\0';
			}
			opt_arg = p;
		}
	}

	char ibuf[PATH_MAX];
	const char *ri = rewrite_exec_path(interp, ibuf, sizeof(ibuf));
	char *new_target = strdup(ri);
	if (!new_target) return;

	size_t argc_orig = 0;
	if (argv) {
		while (argv[argc_orig]) argc_orig++;
	}
	size_t extra = opt_arg ? 3 : 2;
	char **nargv = (char **)calloc(argc_orig + extra + 1, sizeof(char *));
	if (!nargv) {
		free(new_target);
		return;
	}
	size_t idx = 0;
	nargv[idx++] = new_target;
	if (opt_arg) {
		nargv[idx++] = strdup(opt_arg);
	}
	/* The script as the caller named it, as the kernel passes it: its virtual path, translated again when the
	 * interpreter opens it. Passing the translated host path would give the script a second identity ($0, and every
	 * module it loads relative to it), so a runtime that compares paths (node's module cache) loads it twice. */
	nargv[idx++] = strdup(path);
	for (size_t i = 1; i < argc_orig; i++) {
		nargv[idx++] = strdup(argv[i]);
	}
	nargv[idx] = NULL;

	size_t ntlen = strlen(new_target);
	if (ntlen < target_sz) {
		memcpy(target_buf, new_target, ntlen + 1);
	}
	*out_argv = nargv;
	*out_free_argv = 1;
}

#if defined(__APPLE__)
static pthread_once_t g_sqlite_vfs_once = PTHREAD_ONCE_INIT;
static sqlite3_vfs g_kakt_sqlite_vfs;

static int kakt_vfs_xFullPathname(sqlite3_vfs *pVfs, const char *zName, int nOut, char *zOut) {
	sqlite3_vfs *orig = (sqlite3_vfs *)pVfs->pAppData;
	char buf[PATH_MAX];
	const char *tp = zName ? translate_path(zName, buf, sizeof(buf)) : zName;
	return orig->xFullPathname(orig, tp, nOut, zOut);
}

static int kakt_vfs_xOpen(sqlite3_vfs *pVfs, sqlite3_filename zName, sqlite3_file *pFile, int flags, int *pOutFlags) {
	sqlite3_vfs *orig = (sqlite3_vfs *)pVfs->pAppData;
	char buf[PATH_MAX];
	const char *tp = zName ? translate_path(zName, buf, sizeof(buf)) : NULL;
	return orig->xOpen(orig, tp, pFile, flags, pOutFlags);
}

static int kakt_vfs_xDelete(sqlite3_vfs *pVfs, const char *zName, int syncDir) {
	sqlite3_vfs *orig = (sqlite3_vfs *)pVfs->pAppData;
	char buf[PATH_MAX];
	const char *tp = zName ? translate_path(zName, buf, sizeof(buf)) : zName;
	return orig->xDelete(orig, tp, syncDir);
}

static int kakt_vfs_xAccess(sqlite3_vfs *pVfs, const char *zName, int flags, int *pResOut) {
	sqlite3_vfs *orig = (sqlite3_vfs *)pVfs->pAppData;
	char buf[PATH_MAX];
	const char *tp = zName ? translate_path(zName, buf, sizeof(buf)) : zName;
	return orig->xAccess(orig, tp, flags, pResOut);
}

static void register_kakt_sqlite_vfs_once(void) {
	if (!actor_root()) return;
	sqlite3_vfs *orig = sqlite3_vfs_find("unix");
	if (!orig) return;
	memcpy(&g_kakt_sqlite_vfs, orig, sizeof(sqlite3_vfs));
	g_kakt_sqlite_vfs.pNext = NULL;
	g_kakt_sqlite_vfs.zName = "kakt-unix";
	g_kakt_sqlite_vfs.pAppData = orig;
	g_kakt_sqlite_vfs.xOpen = kakt_vfs_xOpen;
	g_kakt_sqlite_vfs.xDelete = kakt_vfs_xDelete;
	g_kakt_sqlite_vfs.xAccess = kakt_vfs_xAccess;
	g_kakt_sqlite_vfs.xFullPathname = kakt_vfs_xFullPathname;
	sqlite3_vfs_register(&g_kakt_sqlite_vfs, 1);
}

static void ensure_kakt_sqlite_vfs(void) {
	pthread_once(&g_sqlite_vfs_once, register_kakt_sqlite_vfs_once);
}

__attribute__((constructor)) static void kakt_shim_init(void) {
	ensure_kakt_sqlite_vfs();
}

static int my_sqlite3_open(const char *filename, sqlite3 **ppDb) {
	ensure_kakt_sqlite_vfs();
	char buf[PATH_MAX];
	const char *tp = filename ? translate_path(filename, buf, sizeof(buf)) : filename;
	return sqlite3_open(tp, ppDb);
}

static int my_sqlite3_open_v2(const char *filename, sqlite3 **ppDb, int flags, const char *zVfs) {
	ensure_kakt_sqlite_vfs();
	char buf[PATH_MAX];
	const char *tp = filename ? translate_path(filename, buf, sizeof(buf)) : filename;
	const char *vfs = (!zVfs || strcmp(zVfs, "unix") == 0) ? "kakt-unix" : zVfs;
	return sqlite3_open_v2(tp, ppDb, flags, vfs);
}

static int my_sqlite3_open16(const void *filename, sqlite3 **ppDb) {
	ensure_kakt_sqlite_vfs();
	return sqlite3_open16(filename, ppDb);
}

static int my_execve(const char *path, char *const argv[], char *const envp[]) {
	char tbuf[PATH_MAX];
	char **nargv = NULL;
	char **nenvp = NULL;
	int free_argv = 0;
	prepare_exec_target(path, argv, envp, tbuf, sizeof(tbuf), &nargv, &free_argv, &nenvp);
	int rc = execve(tbuf, nargv, nenvp);
	int saved = errno;
	if (free_argv) free_strv(nargv);
	if (nenvp != envp && nenvp != current_environ()) free_strv(nenvp);
	errno = saved;
	return rc;
}

static int my_execv(const char *path, char *const argv[]) {
	return my_execve(path, argv, current_environ());
}

static int my_execvP(const char *file, const char *search_path, char *const argv[]) {
	char resolved[PATH_MAX];
	if (!resolve_in_search_path(file, search_path, resolved, sizeof(resolved))) {
		errno = ENOENT;
		return -1;
	}
	return my_execve(resolved, argv, current_environ());
}

static int my_execvp(const char *file, char *const argv[]) {
	return my_execvP(file, getenv("PATH"), argv);
}

static int my_posix_spawn(
	pid_t *pid,
	const char *path,
	const posix_spawn_file_actions_t *file_actions,
	const posix_spawnattr_t *attrp,
	char *const argv[],
	char *const envp[]
) {
	char tbuf[PATH_MAX];
	char **nargv = NULL;
	char **nenvp = NULL;
	int free_argv = 0;
	prepare_exec_target(path, argv, envp, tbuf, sizeof(tbuf), &nargv, &free_argv, &nenvp);
	int rc = posix_spawn(pid, tbuf, file_actions, attrp, nargv, nenvp);
	if (free_argv) free_strv(nargv);
	if (nenvp != envp && nenvp != current_environ()) free_strv(nenvp);
	return rc;
}

static int my_posix_spawnp(
	pid_t *pid,
	const char *file,
	const posix_spawn_file_actions_t *file_actions,
	const posix_spawnattr_t *attrp,
	char *const argv[],
	char *const envp[]
) {
	char resolved[PATH_MAX];
	if (!resolve_in_search_path(file, getenv("PATH"), resolved, sizeof(resolved))) {
		return ENOENT;
	}
	return my_posix_spawn(pid, resolved, file_actions, attrp, argv, envp);
}

static int my_posix_spawn_file_actions_addopen(
	posix_spawn_file_actions_t *file_actions,
	int fildes,
	const char *path,
	int oflag,
	mode_t mode
) {
	char buf[PATH_MAX];
	const char *tp = path ? translate_path(path, buf, sizeof(buf)) : path;
	return posix_spawn_file_actions_addopen(file_actions, fildes, tp, oflag, mode);
}

typedef int (*addchdir_fn_t)(posix_spawn_file_actions_t *, const char *);

static int my_posix_spawn_file_actions_addchdir_np(
	posix_spawn_file_actions_t *file_actions,
	const char *path
) {
	addchdir_fn_t real_fn = (addchdir_fn_t)dlsym(RTLD_NEXT, "posix_spawn_file_actions_addchdir_np");
	if (!real_fn) return ENOSYS;
	char buf[PATH_MAX];
	const char *tp = path ? translate_path(path, buf, sizeof(buf)) : path;
	return real_fn(file_actions, tp);
}

static int my_posix_spawn_file_actions_addchdir(
	posix_spawn_file_actions_t *file_actions,
	const char *path
) {
	addchdir_fn_t real_fn = (addchdir_fn_t)dlsym(RTLD_NEXT, "posix_spawn_file_actions_addchdir");
	if (!real_fn) return ENOSYS;
	char buf[PATH_MAX];
	const char *tp = path ? translate_path(path, buf, sizeof(buf)) : path;
	return real_fn(file_actions, tp);
}

int posix_spawn_file_actions_addchdir_np(
	posix_spawn_file_actions_t *file_actions,
	const char *path
) {
	return my_posix_spawn_file_actions_addchdir_np(file_actions, path);
}

int posix_spawn_file_actions_addchdir(
	posix_spawn_file_actions_t *file_actions,
	const char *path
) {
	return my_posix_spawn_file_actions_addchdir(file_actions, path);
}

extern int open$NOCANCEL(const char *, int, ...);
static int my_open_nocancel(const char *path, int oflag, ...) {
	char buf[PATH_MAX];
	const char *tp = translate_path(path, buf, sizeof(buf));
	if (oflag & O_CREAT) {
		va_list ap;
		va_start(ap, oflag);
		mode_t mode = (mode_t)va_arg(ap, int);
		va_end(ap);
		return open$NOCANCEL(tp, oflag, mode);
	}
	return open$NOCANCEL(tp, oflag);
}

extern DIR *__opendir2(const char *, int);
static DIR *my_opendir2(const char *name, int flags) {
	char buf[PATH_MAX];
	return __opendir2(translate_path(name, buf, sizeof(buf)), flags);
}

extern char *realpath$DARWIN_EXTSN(const char *, char *);
static char *my_realpath_extsn(const char *path, char *resolved_path) {
	char buf[PATH_MAX], tmp[PATH_MAX];
	char *r = realpath$DARWIN_EXTSN(translate_path(path, buf, sizeof(buf)), tmp);
	if (!r) return NULL;
	char virt[PATH_MAX];
	const char *res = (untranslate_path(tmp, virt, sizeof(virt)) >= 0) ? virt : tmp;
	if (resolved_path) {
		strcpy(resolved_path, res);
		return resolved_path;
	}
	return strdup(res);
}

extern int guarded_open_np(const char *, const uint64_t *, unsigned int, int, ...);
static int my_guarded_open_np(const char *path, const uint64_t *guard, unsigned int guardflags, int flags, ...) {
	char buf[PATH_MAX];
	const char *tp = translate_path(path, buf, sizeof(buf));
	if (flags & O_CREAT) {
		va_list ap;
		va_start(ap, flags);
		mode_t mode = (mode_t)va_arg(ap, int);
		va_end(ap);
		return guarded_open_np(tp, guard, guardflags, flags, mode);
	}
	return guarded_open_np(tp, guard, guardflags, flags);
}

extern int guarded_open_dprotected_np(const char *, const uint64_t *, unsigned int, int, int, int, ...);
static int my_guarded_open_dprotected_np(const char *path, const uint64_t *guard, unsigned int guardflags, int flags, int dpclass, int dpflags, ...) {
	char buf[PATH_MAX];
	const char *tp = translate_path(path, buf, sizeof(buf));
	if (flags & O_CREAT) {
		va_list ap;
		va_start(ap, dpflags);
		mode_t mode = (mode_t)va_arg(ap, int);
		va_end(ap);
		return guarded_open_dprotected_np(tp, guard, guardflags, flags, dpclass, dpflags, mode);
	}
	return guarded_open_dprotected_np(tp, guard, guardflags, flags, dpclass, dpflags);
}

DYLD_INTERPOSE(my_open, open)
DYLD_INTERPOSE(my_open_nocancel, open$NOCANCEL)
DYLD_INTERPOSE(my_openat, openat)
DYLD_INTERPOSE(my_guarded_open_np, guarded_open_np)
DYLD_INTERPOSE(my_guarded_open_dprotected_np, guarded_open_dprotected_np)
DYLD_INTERPOSE(my_fopen, fopen)
DYLD_INTERPOSE(my_freopen, freopen)
DYLD_INTERPOSE(my_mkdir, mkdir)
DYLD_INTERPOSE(my_mkdirat, mkdirat)
DYLD_INTERPOSE(my_rmdir, rmdir)
DYLD_INTERPOSE(my_unlink, unlink)
DYLD_INTERPOSE(my_unlinkat, unlinkat)
DYLD_INTERPOSE(my_remove, remove)
DYLD_INTERPOSE(my_rename, rename)
DYLD_INTERPOSE(my_renameat, renameat)
DYLD_INTERPOSE(my_link, link)
DYLD_INTERPOSE(my_linkat, linkat)
DYLD_INTERPOSE(my_stat, stat)
DYLD_INTERPOSE(my_lstat, lstat)
DYLD_INTERPOSE(my_fstatat, fstatat)
DYLD_INTERPOSE(my_statfs, statfs)
DYLD_INTERPOSE(my_statvfs, statvfs)
DYLD_INTERPOSE(my_access, access)
DYLD_INTERPOSE(my_faccessat, faccessat)
DYLD_INTERPOSE(my_chmod, chmod)
DYLD_INTERPOSE(my_fchmodat, fchmodat)
DYLD_INTERPOSE(my_truncate, truncate)
DYLD_INTERPOSE(my_utimensat, utimensat)
DYLD_INTERPOSE(my_utimes, utimes)
DYLD_INTERPOSE(my_lutimes, lutimes)
DYLD_INTERPOSE(my_chown, chown)
DYLD_INTERPOSE(my_lchown, lchown)
DYLD_INTERPOSE(my_fchownat, fchownat)
DYLD_INTERPOSE(my_pathconf, pathconf)
DYLD_INTERPOSE(my_chflags, chflags)
DYLD_INTERPOSE(my_lchflags, lchflags)
DYLD_INTERPOSE(my_getxattr, getxattr)
DYLD_INTERPOSE(my_setxattr, setxattr)
DYLD_INTERPOSE(my_removexattr, removexattr)
DYLD_INTERPOSE(my_listxattr, listxattr)
DYLD_INTERPOSE(my_copyfile, copyfile)
DYLD_INTERPOSE(my_clonefile, clonefile)
DYLD_INTERPOSE(my_clonefileat, clonefileat)
DYLD_INTERPOSE(my_chdir, chdir)
DYLD_INTERPOSE(my_getcwd, getcwd)
DYLD_INTERPOSE(my_opendir, opendir)
DYLD_INTERPOSE(my_opendir2, __opendir2)
DYLD_INTERPOSE(my_symlink, symlink)
DYLD_INTERPOSE(my_symlinkat, symlinkat)
DYLD_INTERPOSE(my_readlink, readlink)
DYLD_INTERPOSE(my_readlinkat, readlinkat)
DYLD_INTERPOSE(my_dlopen, dlopen)
DYLD_INTERPOSE(my_realpath, realpath)
DYLD_INTERPOSE(my_realpath_extsn, realpath$DARWIN_EXTSN)
DYLD_INTERPOSE(my_mkdtemp, mkdtemp)
DYLD_INTERPOSE(my_mkstemp, mkstemp)
DYLD_INTERPOSE(my_mkstemps, mkstemps)
DYLD_INTERPOSE(my_mkostemp, mkostemp)
DYLD_INTERPOSE(my_mkostemps, mkostemps)
DYLD_INTERPOSE(my_execve, execve)
DYLD_INTERPOSE(my_execv, execv)
DYLD_INTERPOSE(my_execvp, execvp)
DYLD_INTERPOSE(my_execvP, execvP)
DYLD_INTERPOSE(my_posix_spawn, posix_spawn)
DYLD_INTERPOSE(my_posix_spawnp, posix_spawnp)
DYLD_INTERPOSE(my_posix_spawn_file_actions_addopen, posix_spawn_file_actions_addopen)
DYLD_INTERPOSE(my_posix_spawn_file_actions_addchdir_np, posix_spawn_file_actions_addchdir_np)
DYLD_INTERPOSE(my_posix_spawn_file_actions_addchdir, posix_spawn_file_actions_addchdir)
DYLD_INTERPOSE(my_sqlite3_open, sqlite3_open)
DYLD_INTERPOSE(my_sqlite3_open_v2, sqlite3_open_v2)
DYLD_INTERPOSE(my_sqlite3_open16, sqlite3_open16)
DYLD_INTERPOSE(my_bind, bind)
DYLD_INTERPOSE(my_connect, connect)
#else
int open(const char *p, int f, ...) {
	va_list ap; mode_t m = 0;
	if (f & O_CREAT) { va_start(ap, f); m = (mode_t)va_arg(ap, int); va_end(ap); return my_open(p, f, m); }
	return my_open(p, f);
}
int open64(const char *p, int f, ...) {
	va_list ap; mode_t m = 0;
	if (f & O_CREAT) { va_start(ap, f); m = (mode_t)va_arg(ap, int); va_end(ap); return my_open(p, f, m); }
	return my_open(p, f);
}
int openat(int fd, const char *p, int f, ...) {
	va_list ap; mode_t m = 0;
	if (f & O_CREAT) { va_start(ap, f); m = (mode_t)va_arg(ap, int); va_end(ap); return my_openat(fd, p, f, m); }
	return my_openat(fd, p, f);
}
int openat64(int fd, const char *p, int f, ...) {
	va_list ap; mode_t m = 0;
	if (f & O_CREAT) { va_start(ap, f); m = (mode_t)va_arg(ap, int); va_end(ap); return my_openat(fd, p, f, m); }
	return my_openat(fd, p, f);
}
FILE *fopen(const char *p, const char *m) { return my_fopen(p, m); }
FILE *fopen64(const char *p, const char *m) { return my_fopen(p, m); }
FILE *freopen(const char *p, const char *m, FILE *s) { return my_freopen(p, m, s); }
FILE *freopen64(const char *p, const char *m, FILE *s) { return my_freopen(p, m, s); }
int mkdir(const char *p, mode_t m) { return my_mkdir(p, m); }
int mkdirat(int fd, const char *p, mode_t m) { return my_mkdirat(fd, p, m); }
int rmdir(const char *p) { return my_rmdir(p); }
int unlink(const char *p) { return my_unlink(p); }
int unlinkat(int fd, const char *p, int f) { return my_unlinkat(fd, p, f); }
int remove(const char *p) { return my_remove(p); }
int rename(const char *o, const char *n) { return my_rename(o, n); }
int renameat(int ofd, const char *o, int nfd, const char *n) { return my_renameat(ofd, o, nfd, n); }
int link(const char *o, const char *n) { return my_link(o, n); }
int linkat(int ofd, const char *o, int nfd, const char *n, int f) { return my_linkat(ofd, o, nfd, n, f); }
int stat(const char *p, struct stat *s) { return my_stat(p, s); }
int lstat(const char *p, struct stat *s) { return my_lstat(p, s); }
int fstatat(int fd, const char *p, struct stat *s, int f) { return my_fstatat(fd, p, s, f); }
int statfs(const char *p, struct statfs *b) { return my_statfs(p, b); }
int statvfs(const char *p, struct statvfs *b) { return my_statvfs(p, b); }
int access(const char *p, int m) { return my_access(p, m); }
int faccessat(int fd, const char *p, int m, int f) { return my_faccessat(fd, p, m, f); }
int chmod(const char *p, mode_t m) { return my_chmod(p, m); }
int fchmodat(int fd, const char *p, mode_t m, int f) { return my_fchmodat(fd, p, m, f); }
int truncate(const char *p, off_t l) { return my_truncate(p, l); }
int utimensat(int fd, const char *p, const struct timespec t[2], int f) { return my_utimensat(fd, p, t, f); }
int utimes(const char *p, const struct timeval t[2]) { return my_utimes(p, t); }
int lutimes(const char *p, const struct timeval t[2]) { return my_lutimes(p, t); }
int chown(const char *p, uid_t o, gid_t g) { return my_chown(p, o, g); }
int lchown(const char *p, uid_t o, gid_t g) { return my_lchown(p, o, g); }
int fchownat(int fd, const char *p, uid_t o, gid_t g, int f) { return my_fchownat(fd, p, o, g, f); }
long pathconf(const char *p, int n) { return my_pathconf(p, n); }
ssize_t getxattr(const char *p, const char *n, void *v, size_t s) { return my_getxattr(p, n, v, s); }
ssize_t lgetxattr(const char *p, const char *n, void *v, size_t s) { return my_lgetxattr(p, n, v, s); }
int setxattr(const char *p, const char *n, const void *v, size_t s, int f) { return my_setxattr(p, n, v, s, f); }
int lsetxattr(const char *p, const char *n, const void *v, size_t s, int f) { return my_lsetxattr(p, n, v, s, f); }
int removexattr(const char *p, const char *n) { return my_removexattr(p, n); }
int lremovexattr(const char *p, const char *n) { return my_lremovexattr(p, n); }
ssize_t listxattr(const char *p, char *l, size_t s) { return my_listxattr(p, l, s); }
ssize_t llistxattr(const char *p, char *l, size_t s) { return my_llistxattr(p, l, s); }
int chdir(const char *p) { return my_chdir(p); }
char *getcwd(char *b, size_t n) { return my_getcwd(b, n); }
DIR *opendir(const char *p) { return my_opendir(p); }
int symlink(const char *t, const char *l) { return my_symlink(t, l); }
int symlinkat(const char *t, int fd, const char *l) { return my_symlinkat(t, fd, l); }
ssize_t readlink(const char *p, char *b, size_t n) { return my_readlink(p, b, n); }
ssize_t readlinkat(int fd, const char *p, char *b, size_t n) { return my_readlinkat(fd, p, b, n); }
void *dlopen(const char *p, int m) { return my_dlopen(p, m); }
char *realpath(const char *p, char *r) { return my_realpath(p, r); }
char *mkdtemp(char *t) { return my_mkdtemp(t); }
int mkstemp(char *t) { return my_mkstemp(t); }
int mkstemp64(char *t) { return my_mkstemp(t); }
int mkstemps(char *t, int s) { return my_mkstemps(t, s); }
int mkostemp(char *t, int f) { return my_mkostemp(t, f); }
int mkostemp64(char *t, int f) { return my_mkostemp(t, f); }
int mkostemps(char *t, int s, int f) { return my_mkostemps(t, s, f); }
int execve(const char *p, char *const argv[], char *const envp[]) {
	REAL_DECL(int, execve, (const char *, char *const [], char *const []))
	char tbuf[PATH_MAX];
	char **nargv = NULL, **nenvp = NULL;
	int free_argv = 0;
	prepare_exec_target(p, argv, envp, tbuf, sizeof(tbuf), &nargv, &free_argv, &nenvp);
	int rc = REAL_CALL(execve)(tbuf, nargv, nenvp);
	int saved = errno;
	if (free_argv) free_strv(nargv);
	if (nenvp != envp && nenvp != current_environ()) free_strv(nenvp);
	errno = saved;
	return rc;
}
int execv(const char *p, char *const argv[]) { return execve(p, argv, current_environ()); }
int execvp(const char *file, char *const argv[]) {
	char resolved[PATH_MAX];
	if (!resolve_in_search_path(file, getenv("PATH"), resolved, sizeof(resolved))) { errno = ENOENT; return -1; }
	return execve(resolved, argv, current_environ());
}
int posix_spawn(pid_t *pid, const char *p, const posix_spawn_file_actions_t *fa, const posix_spawnattr_t *ap, char *const argv[], char *const envp[]) {
	REAL_DECL(int, posix_spawn, (pid_t *, const char *, const posix_spawn_file_actions_t *, const posix_spawnattr_t *, char *const [], char *const []))
	char tbuf[PATH_MAX];
	char **nargv = NULL, **nenvp = NULL;
	int free_argv = 0;
	prepare_exec_target(p, argv, envp, tbuf, sizeof(tbuf), &nargv, &free_argv, &nenvp);
	int rc = REAL_CALL(posix_spawn)(pid, tbuf, fa, ap, nargv, nenvp);
	if (free_argv) free_strv(nargv);
	if (nenvp != envp && nenvp != current_environ()) free_strv(nenvp);
	return rc;
}
int posix_spawnp(pid_t *pid, const char *file, const posix_spawn_file_actions_t *fa, const posix_spawnattr_t *ap, char *const argv[], char *const envp[]) {
	char resolved[PATH_MAX];
	if (!resolve_in_search_path(file, getenv("PATH"), resolved, sizeof(resolved))) return ENOENT;
	return posix_spawn(pid, resolved, fa, ap, argv, envp);
}
int posix_spawn_file_actions_addchdir_np(posix_spawn_file_actions_t *fa, const char *p) {
	REAL_DECL(int, posix_spawn_file_actions_addchdir_np, (posix_spawn_file_actions_t *, const char *))
	if (!real_fn) return ENOSYS;
	char buf[PATH_MAX];
	const char *tp = p ? translate_path(p, buf, sizeof(buf)) : p;
	return real_fn(fa, tp);
}
int bind(int s, const struct sockaddr *a, socklen_t l) { return my_bind(s, a, l); }
int connect(int s, const struct sockaddr *a, socklen_t l) { return my_connect(s, a, l); }
#endif
`

func actorShimSourceSHA256() string {
	sum := sha256.Sum256([]byte(actorShimCSource))
	return hex.EncodeToString(sum[:])
}

func actorShimFilename() string {
	if runtime.GOOS == "darwin" {
		return "libkakt_actor_shim.dylib"
	}
	return "libkakt_actor_shim.so"
}

func actorShimEnvKey() string {
	if runtime.GOOS == "darwin" {
		return "DYLD_INSERT_LIBRARIES"
	}
	return "LD_PRELOAD"
}

func compileActorShim(ctx context.Context, dstPath string) error {
	cc, err := exec.LookPath("cc")
	if err != nil {
		if cc2, err2 := exec.LookPath("clang"); err2 == nil {
			cc = cc2
		} else if cc3, err3 := exec.LookPath("gcc"); err3 == nil {
			cc = cc3
		} else {
			return fmt.Errorf("compiling actor cluster-contract shim requires a C compiler (`cc`/`clang`/`gcc`) in PATH")
		}
	}
	tmpSrc := dstPath + ".c"
	if err := os.WriteFile(tmpSrc, []byte(actorShimCSource), 0o644); err != nil {
		return err
	}
	defer os.Remove(tmpSrc)

	tmpOut := dstPath + ".tmp"
	if runtime.GOOS == "darwin" {
		if runtime.GOARCH == "arm64" {
			lipoPath, lipoErr := exec.LookPath("lipo")
			if lipoErr == nil {
				slice64 := tmpOut + ".arm64"
				slice64e := tmpOut + ".arm64e"
				defer func() {
					_ = os.Remove(slice64)
					_ = os.Remove(slice64e)
				}()
				for _, arch := range []struct {
					flag string
					out  string
				}{
					{"arm64", slice64},
					{"arm64e", slice64e},
				} {
					cmd := exec.CommandContext(ctx, cc, "-O2", "-fPIC", "-shared", "-lsqlite3", "-lpthread", "-arch", arch.flag, "-o", arch.out, tmpSrc)
					if out, cErr := cmd.CombinedOutput(); cErr != nil {
						return fmt.Errorf("compiling %s (%s) (%w):\n%s", filepath.Base(dstPath), arch.flag, cErr, strings.TrimSpace(string(out)))
					}
				}
				lcmd := exec.CommandContext(ctx, lipoPath, "-create", slice64, slice64e, "-output", tmpOut)
				if out, lErr := lcmd.CombinedOutput(); lErr != nil {
					_ = os.Remove(tmpOut)
					return fmt.Errorf("lipo %s (%w):\n%s", filepath.Base(dstPath), lErr, strings.TrimSpace(string(out)))
				}
				if err := os.Chmod(tmpOut, 0o755); err != nil {
					return err
				}
				return os.Rename(tmpOut, dstPath)
			}
		}
		cmd := exec.CommandContext(ctx, cc, "-O2", "-fPIC", "-shared", "-lsqlite3", "-lpthread", "-o", tmpOut, tmpSrc)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			_ = os.Remove(tmpOut)
			return fmt.Errorf("compiling %s (%w):\n%s", filepath.Base(dstPath), cErr, strings.TrimSpace(string(out)))
		}
		if err := os.Chmod(tmpOut, 0o755); err != nil {
			return err
		}
		return os.Rename(tmpOut, dstPath)
	}

	args := []string{"-O2", "-fPIC", "-shared", "-ldl", "-lpthread", "-o", tmpOut, tmpSrc}
	cmd := exec.CommandContext(ctx, cc, args...)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		_ = os.Remove(tmpOut)
		return fmt.Errorf("compiling %s (%w):\n%s", filepath.Base(dstPath), cErr, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(tmpOut, 0o755); err != nil {
		return err
	}
	return os.Rename(tmpOut, dstPath)
}

// prepareActorRootfs ensures every cluster directory contract exists inside an Actor's
// isolated rootfs directory on the host: /data, /data/workspace, /run/kagent/artifacts,
// /run/kagent/identity, /run/kagent/egress, /var/run/secrets/tokens, /config.
func prepareActorRootfs(actorRoot string) error {
	absRoot, err := filepath.Abs(actorRoot)
	if err != nil {
		return fmt.Errorf("resolving actor rootfs path %q: %w", actorRoot, err)
	}
	for _, rel := range []string{
		"data",
		"data/workspace",
		"run/kagent/artifacts",
		"run/kagent/identity",
		"run/kagent/egress",
		"var/run/secrets/tokens",
		"config",
	} {
		if err := os.MkdirAll(filepath.Join(absRoot, filepath.FromSlash(rel)), 0o755); err != nil {
			return fmt.Errorf("preparing actor rootfs %q: %w", rel, err)
		}
	}
	wsLink := filepath.Join(absRoot, "workspace")
	wsTarget := filepath.Join(absRoot, "data", "workspace")
	if cur, lErr := os.Readlink(wsLink); lErr == nil {
		if cur == wsTarget {
			return nil
		}
		_ = os.Remove(wsLink)
	} else if st, sErr := os.Lstat(wsLink); sErr == nil && !st.IsDir() {
		_ = os.Remove(wsLink)
	} else if sErr == nil && st.IsDir() {
		return nil
	}
	if err := os.Symlink(wsTarget, wsLink); err != nil {
		return fmt.Errorf("linking /workspace -> /data/workspace: %w", err)
	}
	return nil
}
