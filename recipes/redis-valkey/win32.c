#define QD_WIN32_IMPLEMENTATION
#include "win32.h"
#include <bcrypt.h>
#include <stdarg.h>
#include <wchar.h>

struct socket_entry {
    SOCKET handle;
    bool nonblocking;
};

static struct socket_entry sockets[QD_SOCKET_CAPACITY];
static unsigned int socket_hint;
static SRWLOCK socket_lock = SRWLOCK_INIT;
static INIT_ONCE network_once = INIT_ONCE_STATIC_INIT;

static BOOL CALLBACK start_network(PINIT_ONCE once, PVOID argument, PVOID *context)
{
    WSADATA data;
    (void)once;
    (void)argument;
    (void)context;
    return WSAStartup(MAKEWORD(2, 2), &data) == 0;
}

int qdNetworkInit(void)
{
    if (InitOnceExecuteOnce(&network_once, start_network, NULL, NULL)) return 0;
    errno = EIO;
    return -1;
}

int qdWinsockError(int error)
{
    switch (error) {
    case 0: return 0;
    case WSAEACCES: return EACCES;
    case WSAEADDRINUSE: return EADDRINUSE;
    case WSAEADDRNOTAVAIL: return EADDRNOTAVAIL;
    case WSAEAFNOSUPPORT: return EAFNOSUPPORT;
    case WSAEALREADY: return EALREADY;
    case WSAECONNABORTED: return ECONNABORTED;
    case WSAECONNREFUSED: return ECONNREFUSED;
    case WSAECONNRESET: return ECONNRESET;
    case WSAEHOSTUNREACH: return EHOSTUNREACH;
    case WSAEINPROGRESS: return EINPROGRESS;
    case WSAEINTR: return EINTR;
    case WSAEINVAL: return EINVAL;
    case WSAEISCONN: return EISCONN;
    case WSAEMFILE: return EMFILE;
    case WSAENETDOWN: return ENETDOWN;
    case WSAENETUNREACH: return ENETUNREACH;
    case WSAENOBUFS: return ENOBUFS;
    case WSAENOPROTOOPT: return ENOPROTOOPT;
    case WSAENOTCONN: return ENOTCONN;
    case WSAENOTSOCK: return EBADF;
    case WSAEOPNOTSUPP: return ENOTSUP;
    case WSAEPROTONOSUPPORT: return EPROTONOSUPPORT;
    case WSAESHUTDOWN: return EPIPE;
    case WSAETIMEDOUT: return ETIMEDOUT;
    case WSAEWOULDBLOCK: return EAGAIN;
    default: return EIO;
    }
}

static int socket_result(int result)
{
    if (result == SOCKET_ERROR) errno = qdWinsockError(WSAGetLastError());
    return result;
}

static int remember_socket(SOCKET handle)
{
    if (handle == INVALID_SOCKET) return socket_result(SOCKET_ERROR);
    /* OpenSSL's socket BIO takes an int even when Winsock handles are wider. */
    if (handle > INT_MAX) {
        closesocket(handle);
        errno = EOVERFLOW;
        return -1;
    }
    SetHandleInformation((HANDLE)handle, HANDLE_FLAG_INHERIT, 0);
    AcquireSRWLockExclusive(&socket_lock);
    for (unsigned int i = 0; i < QD_SOCKET_CAPACITY; i++) {
        unsigned int slot = (socket_hint + i) % QD_SOCKET_CAPACITY;
        if (!sockets[slot].handle) {
            sockets[slot] = (struct socket_entry){ .handle = handle };
            socket_hint = (slot + 1) % QD_SOCKET_CAPACITY;
            ReleaseSRWLockExclusive(&socket_lock);
            return QD_SOCKET_BASE + (int)slot;
        }
    }
    ReleaseSRWLockExclusive(&socket_lock);
    closesocket(handle);
    errno = EMFILE;
    return -1;
}

SOCKET qdSocketHandle(int fd)
{
    if (fd < 0) return INVALID_SOCKET;
    if (fd < QD_SOCKET_BASE) return INVALID_SOCKET;
    unsigned int slot = (unsigned int)(fd - QD_SOCKET_BASE);
    if (slot >= QD_SOCKET_CAPACITY) return INVALID_SOCKET;
    AcquireSRWLockShared(&socket_lock);
    SOCKET handle = sockets[slot].handle;
    ReleaseSRWLockShared(&socket_lock);
    return handle ? handle : INVALID_SOCKET;
}

int qdOpenSocket(int family, int type, int protocol)
{
    if (qdNetworkInit() < 0) return -1;
    return remember_socket(WSASocketW(family, type, protocol, NULL, 0,
                                      WSA_FLAG_OVERLAPPED | WSA_FLAG_NO_HANDLE_INHERIT));
}

int qdAccept(int fd, struct sockaddr *address, int *size)
{
    return remember_socket(accept(qdSocketHandle(fd), address, size));
}

int qdConnect(int fd, const struct sockaddr *address, int size)
{
    int result = connect(qdSocketHandle(fd), address, size);
    if (result == SOCKET_ERROR) {
        int error = WSAGetLastError();
        errno = error == WSAEWOULDBLOCK ? EINPROGRESS : qdWinsockError(error);
    }
    return result;
}

int qdBind(int fd, const struct sockaddr *address, int size)
{
    return socket_result(bind(qdSocketHandle(fd), address, size));
}

int qdListen(int fd, int backlog)
{
    return socket_result(listen(qdSocketHandle(fd), backlog));
}

int qdGetSockName(int fd, struct sockaddr *address, int *size)
{
    return socket_result(getsockname(qdSocketHandle(fd), address, size));
}

int qdGetPeerName(int fd, struct sockaddr *address, int *size)
{
    return socket_result(getpeername(qdSocketHandle(fd), address, size));
}

int qdGetSockOpt(int fd, int level, int option, void *value, int *size)
{
    int result = socket_result(getsockopt(qdSocketHandle(fd), level, option, value, size));
    if (!result && level == SOL_SOCKET && option == SO_ERROR)
        *(int *)value = qdWinsockError(*(int *)value);
    return result;
}

int qdSetSockOpt(int fd, int level, int option, const void *value, int size)
{
    SOCKET handle = qdSocketHandle(fd);
    if (level == SOL_SOCKET && option == SO_REUSEADDR) {
        /* Windows SO_REUSEADDR permits a second listener to take traffic. */
        option = SO_EXCLUSIVEADDRUSE;
    }
    if (level == SOL_SOCKET && (option == SO_SNDTIMEO || option == SO_RCVTIMEO)) {
        const struct timeval *timeout = value;
        if (size != sizeof(*timeout) || timeout->tv_sec < 0 || timeout->tv_usec < 0) {
            errno = EINVAL;
            return -1;
        }
        uint64_t milliseconds = (uint64_t)timeout->tv_sec * 1000 + (timeout->tv_usec + 999) / 1000;
        DWORD delay = milliseconds > MAXDWORD ? MAXDWORD : (DWORD)milliseconds;
        return socket_result(setsockopt(handle, level, option, (const char *)&delay, sizeof(delay)));
    }
    return socket_result(setsockopt(handle, level, option, value, size));
}

int qdShutdown(int fd, int how)
{
    return socket_result(shutdown(qdSocketHandle(fd), how));
}

int qdNonBlocking(int fd, int enable)
{
    if (fd < QD_SOCKET_BASE || fd >= QD_SOCKET_BASE + QD_SOCKET_CAPACITY) {
        errno = EBADF;
        return -1;
    }
    u_long mode = !!enable;
    struct socket_entry *entry = &sockets[fd - QD_SOCKET_BASE];
    AcquireSRWLockExclusive(&socket_lock);
    int result = socket_result(ioctlsocket(entry->handle, FIONBIO, &mode));
    if (!result) entry->nonblocking = mode != 0;
    ReleaseSRWLockExclusive(&socket_lock);
    return result;
}

int qdIsNonBlocking(int fd)
{
    if (fd < QD_SOCKET_BASE || fd >= QD_SOCKET_BASE + QD_SOCKET_CAPACITY) {
        errno = EBADF;
        return -1;
    }
    AcquireSRWLockShared(&socket_lock);
    struct socket_entry entry = sockets[fd - QD_SOCKET_BASE];
    ReleaseSRWLockShared(&socket_lock);
    if (entry.handle) return entry.nonblocking;
    errno = EBADF;
    return -1;
}

static unsigned int io_size(size_t size)
{
    return size > INT_MAX ? INT_MAX : (unsigned int)size;
}

ssize_t qdRead(int fd, void *buffer, size_t size)
{
    if (fd < QD_SOCKET_BASE) return _read(fd, buffer, io_size(size));
    return socket_result(recv(qdSocketHandle(fd), buffer, io_size(size), 0));
}

ssize_t qdWrite(int fd, const void *buffer, size_t size)
{
    if (fd < QD_SOCKET_BASE) return _write(fd, buffer, io_size(size));
    return socket_result(send(qdSocketHandle(fd), buffer, io_size(size), 0));
}

ssize_t qdWritev(int fd, const struct iovec *iov, int count)
{
    WSABUF buffers[64];
    DWORD written = 0;
    if (fd < QD_SOCKET_BASE || count < 0) {
        errno = EINVAL;
        return -1;
    }
    if (!count) return 0;
    if (count > (int)(sizeof(buffers) / sizeof(*buffers)))
        count = sizeof(buffers) / sizeof(*buffers);
    for (int i = 0; i < count; i++) {
        buffers[i].buf = iov[i].iov_base;
        buffers[i].len = io_size(iov[i].iov_len);
    }
    if (socket_result(WSASend(qdSocketHandle(fd), buffers, count, &written, 0, NULL, NULL)))
        return -1;
    return written;
}

int qdClose(int fd)
{
    if (fd < 0) {
        errno = EBADF;
        return -1;
    }
    if (fd < QD_SOCKET_BASE) return _close(fd);
    unsigned int slot = (unsigned int)(fd - QD_SOCKET_BASE);
    if (slot >= QD_SOCKET_CAPACITY) {
        errno = EBADF;
        return -1;
    }
    AcquireSRWLockExclusive(&socket_lock);
    SOCKET handle = sockets[slot].handle;
    sockets[slot] = (struct socket_entry){0};
    if (slot < socket_hint) socket_hint = slot;
    ReleaseSRWLockExclusive(&socket_lock);
    if (!handle) {
        errno = EBADF;
        return -1;
    }
    return socket_result(closesocket(handle));
}

int qdSocketPair(int fds[2])
{
    /* Wakeups are polled in the same loop as clients. The loopback pair
     * is created inside that sandbox and only peers with its own endpoint. */
    struct sockaddr_in address = { .sin_family = AF_INET };
    struct sockaddr_in peer;
    int size = sizeof(address);
    int exclusive = 1;
    int listener = -1, writer = -1, reader = -1;
    address.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    listener = qdOpenSocket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (listener < 0 ||
        qdSetSockOpt(listener, SOL_SOCKET, SO_EXCLUSIVEADDRUSE, &exclusive, sizeof(exclusive)) < 0 ||
        qdBind(listener, (struct sockaddr *)&address, sizeof(address)) < 0 ||
        qdListen(listener, 1) < 0 ||
        qdGetSockName(listener, (struct sockaddr *)&address, &size) < 0) goto fail;
    writer = qdOpenSocket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (writer < 0 ||
        qdConnect(writer, (struct sockaddr *)&address, sizeof(address)) < 0 ||
        qdGetSockName(writer, (struct sockaddr *)&address, &size) < 0) goto fail;
    size = sizeof(peer);
    reader = qdAccept(listener, (struct sockaddr *)&peer, &size);
    if (reader < 0) goto fail;
    if (peer.sin_port != address.sin_port || peer.sin_addr.s_addr != address.sin_addr.s_addr) {
        errno = EACCES;
        goto fail;
    }
    qdClose(listener);
    fds[0] = reader;
    fds[1] = writer;
    return 0;
fail: {
    int error = errno;
    if (reader >= 0) qdClose(reader);
    if (writer >= 0) qdClose(writer);
    if (listener >= 0) qdClose(listener);
    errno = error;
    return -1;
}
}

wchar_t *qdWidePath(const char *path)
{
    int count = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, path, -1, NULL, 0);
    if (!count) {
        errno = EINVAL;
        return NULL;
    }
    wchar_t *wide = malloc((size_t)count * sizeof(*wide));
    if (!wide) return NULL;
    if (MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, path, -1, wide, count)) return wide;
    free(wide);
    errno = EINVAL;
    return NULL;
}

int qdOpen(const char *path, int flags, ...)
{
    int mode = 0;
    if (flags & _O_CREAT) {
        va_list arguments;
        va_start(arguments, flags);
        mode = va_arg(arguments, int);
        va_end(arguments);
    }
    wchar_t *wide = qdWidePath(path);
    if (!wide) return -1;
    int result = _wopen(wide, flags | _O_BINARY | _O_NOINHERIT, mode);
    free(wide);
    return result;
}

FILE *qdFopen(const char *path, const char *mode)
{
    wchar_t *wide = qdWidePath(path);
    if (!wide) return NULL;
    wchar_t access[16];
    FILE *file = NULL;
    if (MultiByteToWideChar(CP_UTF8, 0, mode, -1, access, 16)) file = _wfopen(wide, access);
    else errno = EINVAL;
    free(wide);
    return file;
}

int qdRename(const char *source, const char *destination)
{
    wchar_t *from = qdWidePath(source);
    wchar_t *to = qdWidePath(destination);
    int result = -1;
    if (from && to) {
        if (MoveFileExW(from, to, MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)) {
            result = 0;
        } else {
            switch (GetLastError()) {
            case ERROR_FILE_NOT_FOUND:
            case ERROR_PATH_NOT_FOUND: errno = ENOENT; break;
            case ERROR_ACCESS_DENIED:
            case ERROR_SHARING_VIOLATION: errno = EACCES; break;
            case ERROR_NOT_SAME_DEVICE: errno = EXDEV; break;
            case ERROR_DISK_FULL: errno = ENOSPC; break;
            default: errno = EIO; break;
            }
        }
    }
    free(from);
    free(to);
    return result;
}

int qdMkdir(const char *path, int mode)
{
    (void)mode;
    wchar_t *wide = qdWidePath(path);
    if (!wide) return -1;
    int result = _wmkdir(wide);
    free(wide);
    return result;
}

int qdLink(const char *source, const char *destination)
{
    wchar_t *from = qdWidePath(source);
    wchar_t *to = qdWidePath(destination);
    int result = -1;
    if (from && to) {
        if (CreateHardLinkW(to, from, NULL)) result = 0;
        else errno = GetLastError() == ERROR_ALREADY_EXISTS ? EEXIST : EIO;
    }
    free(from);
    free(to);
    return result;
}

int qdChdir(const char *path)
{
    wchar_t *wide = qdWidePath(path);
    if (!wide) return -1;
    int result = _wchdir(wide);
    free(wide);
    return result;
}

int qdUnlink(const char *path)
{
    wchar_t *wide = qdWidePath(path);
    if (!wide) return -1;
    int result = _wunlink(wide);
    free(wide);
    return result;
}

int qdAccess(const char *path, int mode)
{
    wchar_t *wide = qdWidePath(path);
    if (!wide) return -1;
    int result = _waccess(wide, mode & 6);
    free(wide);
    return result;
}

int qdFsync(int fd)
{
    return _commit(fd);
}

int qdTruncate(int fd, int64_t offset)
{
    return _chsize_s(fd, offset) ? -1 : 0;
}

int qdMkstemp(char *pattern)
{
    size_t length = strlen(pattern);
    if (length < 6 || strcmp(pattern + length - 6, "XXXXXX")) {
        errno = EINVAL;
        return -1;
    }
    for (int attempt = 0; attempt < 32; attempt++) {
        unsigned char random[6];
        if (BCryptGenRandom(NULL, random, sizeof(random), BCRYPT_USE_SYSTEM_PREFERRED_RNG) != 0) {
            errno = EIO;
            return -1;
        }
        for (size_t i = 0; i < sizeof(random); i++)
            pattern[length - 6 + i] = "abcdefghijklmnopqrstuvwxyz0123456789"[random[i] % 36];
        int fd = qdOpen(pattern, _O_RDWR | _O_CREAT | _O_EXCL, _S_IREAD | _S_IWRITE);
        if (fd >= 0 || errno != EEXIST) return fd;
    }
    return -1;
}

char *qdGetCwd(char *buffer, int size)
{
    wchar_t *wide = _wgetcwd(NULL, 0);
    if (!wide) return NULL;
    if (!WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide, -1, buffer, size, NULL, NULL)) {
        free(wide);
        errno = ERANGE;
        return NULL;
    }
    free(wide);
    return buffer;
}

char *qdAbsolutePath(const char *path)
{
    wchar_t *wide = qdWidePath(path);
    if (!wide) return NULL;
    wchar_t *absolute = _wfullpath(NULL, wide, 0);
    free(wide);
    if (!absolute) return NULL;
    int size = WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, absolute, -1, NULL, 0, NULL, NULL);
    char *result = size ? malloc(size) : NULL;
    if (result && !WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, absolute, -1, result, size, NULL, NULL)) {
        free(result);
        result = NULL;
    }
    free(absolute);
    return result;
}
