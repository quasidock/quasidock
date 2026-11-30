#ifndef QD_KEYVALUE_WIN32_H
#define QD_KEYVALUE_WIN32_H

#define WIN32_LEAN_AND_MEAN
#define NOMINMAX
#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>
#include <afunix.h>
#include <direct.h>
#include <errno.h>
#include <fcntl.h>
#include <io.h>
#include <limits.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <sys/types.h>
#include <unistd.h>

#undef ERROR
#undef DELETE
#undef IN
#undef OUT
#undef max
#undef min

enum { QD_SOCKET_BASE = 4096, QD_SOCKET_CAPACITY = 65536 };

struct iovec {
    void *iov_base;
    size_t iov_len;
};

int qdNetworkInit(void);
SOCKET qdSocketHandle(int fd);
int qdOpenSocket(int family, int type, int protocol);
int qdAccept(int fd, struct sockaddr *address, int *size);
int qdConnect(int fd, const struct sockaddr *address, int size);
int qdBind(int fd, const struct sockaddr *address, int size);
int qdListen(int fd, int backlog);
int qdGetSockName(int fd, struct sockaddr *address, int *size);
int qdGetPeerName(int fd, struct sockaddr *address, int *size);
int qdSetSockOpt(int fd, int level, int option, const void *value, int size);
int qdGetSockOpt(int fd, int level, int option, void *value, int *size);
int qdShutdown(int fd, int how);
int qdSocketPair(int fds[2]);
int qdNonBlocking(int fd, int enable);
int qdIsNonBlocking(int fd);
ssize_t qdRead(int fd, void *buffer, size_t size);
ssize_t qdWrite(int fd, const void *buffer, size_t size);
ssize_t qdWritev(int fd, const struct iovec *iov, int count);
int qdClose(int fd);
int qdWinsockError(int error);

int qdOpen(const char *path, int flags, ...);
FILE *qdFopen(const char *path, const char *mode);
int qdRename(const char *source, const char *destination);
int qdLink(const char *source, const char *destination);
int qdMkdir(const char *path, int mode);
int qdChdir(const char *path);
int qdUnlink(const char *path);
int qdAccess(const char *path, int mode);
int qdFsync(int fd);
int qdTruncate(int fd, int64_t offset);
int qdMkstemp(char *pattern);
char *qdGetCwd(char *buffer, int size);
char *qdAbsolutePath(const char *path);
wchar_t *qdWidePath(const char *path);

#ifndef QD_WIN32_IMPLEMENTATION
#define socket qdOpenSocket
#define accept qdAccept
#define connect qdConnect
#define bind qdBind
#define listen qdListen
#define getsockname qdGetSockName
#define getpeername qdGetPeerName
#define setsockopt qdSetSockOpt
#define getsockopt qdGetSockOpt
#define shutdown qdShutdown
#define read qdRead
#define write qdWrite
#define writev qdWritev
#define close qdClose
#define open qdOpen
#define fopen qdFopen
#define rename qdRename
#define mkdir qdMkdir
#define chdir qdChdir
#define unlink qdUnlink
#define access qdAccess
#define fsync qdFsync
#define ftruncate qdTruncate
#define mkstemp qdMkstemp
#define getcwd qdGetCwd
#endif

#endif
