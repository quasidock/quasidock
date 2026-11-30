#define QD_WIN32_IMPLEMENTATION
#include "posix.h"
#include <bcrypt.h>
#include <stdarg.h>

int qdFcntl(int fd, int command, ...)
{
    if (command == F_GETFD) return FD_CLOEXEC;
    if (command == F_SETFD) return 0;
    if (fd < QD_SOCKET_BASE || fd >= QD_SOCKET_BASE + QD_SOCKET_CAPACITY) {
        errno = EBADF;
        return -1;
    }
    if (command == F_GETFL) {
        int flag = qdIsNonBlocking(fd);
        return flag < 0 ? -1 : flag ? O_NONBLOCK : 0;
    }
    if (command == F_SETFL) {
        va_list arguments;
        va_start(arguments, command);
        int enable = (va_arg(arguments, int) & O_NONBLOCK) != 0;
        va_end(arguments);
        return qdNonBlocking(fd, enable);
    }
    errno = EINVAL;
    return -1;
}

int qdPoll(struct qdPollFD *fds, unsigned int size, int timeout)
{
    if (!size) {
        Sleep(timeout < 0 ? INFINITE : (DWORD)timeout);
        return 0;
    }
    WSAPOLLFD local[8];
    WSAPOLLFD *native = size <= 8 ? local : malloc(size * sizeof(*native));
    if (!native) return -1;
    for (unsigned int i = 0; i < size; i++)
        native[i] = (WSAPOLLFD){ .fd = qdSocketHandle(fds[i].fd), .events = fds[i].events };
    int result = WSAPoll(native, size, timeout);
    if (result < 0) errno = qdWinsockError(WSAGetLastError());
    else for (unsigned int i = 0; i < size; i++) fds[i].revents = native[i].revents;
    if (native != local) free(native);
    return result;
}

int qdGetRLimit(int resource, struct rlimit *limit)
{
    if (resource == RLIMIT_NOFILE) {
        limit->rlim_cur = limit->rlim_max = QD_SOCKET_CAPACITY;
        return 0;
    }
    errno = ENOSYS;
    return -1;
}

int qdSetRLimit(int resource, const struct rlimit *limit)
{
    if (resource == RLIMIT_NOFILE && limit->rlim_cur <= QD_SOCKET_CAPACITY) return 0;
    errno = ENOSYS;
    return -1;
}

static struct timeval filetime_duration(FILETIME value)
{
    ULARGE_INTEGER ticks = { .LowPart = value.dwLowDateTime, .HighPart = value.dwHighDateTime };
    return (struct timeval){ (long)(ticks.QuadPart / 10000000), (long)(ticks.QuadPart / 10 % 1000000) };
}

int qdGetRUsage(int who, struct rusage *usage)
{
    memset(usage, 0, sizeof(*usage));
    if (who == RUSAGE_CHILDREN) return 0;
    FILETIME created, exited, kernel, user;
    if (!GetProcessTimes(GetCurrentProcess(), &created, &exited, &kernel, &user)) {
        errno = EIO;
        return -1;
    }
    usage->ru_utime = filetime_duration(user);
    usage->ru_stime = filetime_duration(kernel);
    return 0;
}

int qdUname(struct utsname *name)
{
    memset(name, 0, sizeof(*name));
    strcpy(name->sysname, "Windows");
    strcpy(name->machine, "x86_64");
    DWORD size = sizeof(name->nodename);
    GetComputerNameA(name->nodename, &size);
    return 0;
}

int qdGlob(const char *path, int flags, void *error, glob_t *matches)
{
    (void)flags;
    (void)error;
    matches->gl_pathc = 0;
    matches->gl_pathv = NULL;
    wchar_t *wide = qdWidePath(path);
    if (!wide) return GLOB_NOMATCH;
    WIN32_FIND_DATAW data;
    HANDLE find = FindFirstFileW(wide, &data);
    free(wide);
    if (find == INVALID_HANDLE_VALUE) return GLOB_NOMATCH;
    const char *filename = path;
    for (const char *p = path; *p; p++) if (*p == '/' || *p == '\\') filename = p + 1;
    size_t directory_length = filename - path;
    do {
        if (data.dwFileAttributes & FILE_ATTRIBUTE_DIRECTORY) continue;
        int length = WideCharToMultiByte(CP_UTF8, 0, data.cFileName, -1, NULL, 0, NULL, NULL);
        if (!length) continue;
        char *value = malloc(directory_length + length);
        if (!value) goto fail;
        char **paths = realloc(matches->gl_pathv, (matches->gl_pathc + 1) * sizeof(*paths));
        if (!paths) {
            free(value);
            goto fail;
        }
        matches->gl_pathv = paths;
        memcpy(value, path, directory_length);
        WideCharToMultiByte(CP_UTF8, 0, data.cFileName, -1, value + directory_length, length, NULL, NULL);
        paths[matches->gl_pathc++] = value;
    } while (FindNextFileW(find, &data));
    FindClose(find);
    return matches->gl_pathc ? 0 : GLOB_NOMATCH;
fail:
    FindClose(find);
    qdGlobFree(matches);
    return GLOB_NOMATCH;
}

void qdGlobFree(glob_t *matches)
{
    for (size_t i = 0; i < matches->gl_pathc; i++) free(matches->gl_pathv[i]);
    free(matches->gl_pathv);
    matches->gl_pathv = NULL;
    matches->gl_pathc = 0;
}

long qdSysconf(int name)
{
    SYSTEM_INFO info;
    GetSystemInfo(&info);
    switch (name) {
    case _SC_PAGESIZE: return info.dwPageSize;
    case _SC_PHYS_PAGES: {
        MEMORYSTATUSEX memory = { .dwLength = sizeof(memory) };
        if (!GlobalMemoryStatusEx(&memory)) {
            errno = EIO;
            return -1;
        }
        uint64_t pages = memory.ullTotalPhys / info.dwPageSize;
        return pages > LONG_MAX ? LONG_MAX : (long)pages;
    }
    case _SC_NPROCESSORS_ONLN: return info.dwNumberOfProcessors;
    default: errno = EINVAL; return -1;
    }
}

int qdFlock(int fd, int operation)
{
    HANDLE file = (HANDLE)_get_osfhandle(fd);
    OVERLAPPED offset = {0};
    if (operation & LOCK_UN) {
        if (UnlockFileEx(file, 0, 1, 0, &offset)) return 0;
    } else {
        DWORD flags = (operation & LOCK_EX ? LOCKFILE_EXCLUSIVE_LOCK : 0) |
                      (operation & LOCK_NB ? LOCKFILE_FAIL_IMMEDIATELY : 0);
        if (LockFileEx(file, flags, 0, 1, 0, &offset)) return 0;
    }
    errno = GetLastError() == ERROR_LOCK_VIOLATION ? EWOULDBLOCK : EIO;
    return -1;
}

void qdRandomBytes(unsigned char *bytes, size_t count)
{
    while (count) {
        ULONG size = count > ULONG_MAX ? ULONG_MAX : (ULONG)count;
        if (BCryptGenRandom(NULL, bytes, size, BCRYPT_USE_SYSTEM_PREFERRED_RNG) != 0) abort();
        bytes += size;
        count -= size;
    }
}

int qdConsoleGetMode(int fd, struct termios *term)
{
    memset(term, 0, sizeof(*term));
    if (!GetConsoleMode((HANDLE)_get_osfhandle(fd), &term->win_mode)) {
        errno = ENOTTY;
        return -1;
    }
    if (term->win_mode & ENABLE_ECHO_INPUT) term->c_lflag |= ECHO;
    if (term->win_mode & ENABLE_LINE_INPUT) term->c_lflag |= ICANON;
    if (term->win_mode & ENABLE_PROCESSED_INPUT) term->c_lflag |= ISIG;
    return 0;
}

int qdConsoleSetMode(int fd, int when, const struct termios *term)
{
    (void)when;
    DWORD mode = term->win_mode & ~(ENABLE_ECHO_INPUT | ENABLE_LINE_INPUT | ENABLE_PROCESSED_INPUT);
    if (term->c_lflag & ECHO) mode |= ENABLE_ECHO_INPUT;
    if (term->c_lflag & ICANON) mode |= ENABLE_LINE_INPUT;
    if (term->c_lflag & ISIG) mode |= ENABLE_PROCESSED_INPUT;
    if (!(mode & ENABLE_LINE_INPUT)) mode |= ENABLE_VIRTUAL_TERMINAL_INPUT;
    if (SetConsoleMode((HANDLE)_get_osfhandle(fd), mode)) return 0;
    errno = ENOTTY;
    return -1;
}

int qdConsoleSize(int fd, int request, struct winsize *size)
{
    CONSOLE_SCREEN_BUFFER_INFO info;
    if (request == TIOCGWINSZ && GetConsoleScreenBufferInfo((HANDLE)_get_osfhandle(fd), &info)) {
        size->ws_col = info.srWindow.Right - info.srWindow.Left + 1;
        size->ws_row = info.srWindow.Bottom - info.srWindow.Top + 1;
        return 0;
    }
    errno = ENOTTY;
    return -1;
}
