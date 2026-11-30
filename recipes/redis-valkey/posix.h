#ifndef QD_KEYVALUE_POSIX_H
#define QD_KEYVALUE_POSIX_H

#include "win32.h"
#include <sys/timeb.h>

#undef EWOULDBLOCK
#define EWOULDBLOCK EAGAIN

#define SOCKOPTMARKID 0
#define SHUT_RD SD_RECEIVE
#define SHUT_WR SD_SEND
#define SHUT_RDWR SD_BOTH
#define FD_CLOEXEC 1
#define F_GETFD 1
#define F_SETFD 2
#define F_GETFL 3
#define F_SETFL 4
#define O_NONBLOCK 0x10000000
#define O_CLOEXEC _O_NOINHERIT
#define O_DIRECTORY 0x20000000
#define O_DSYNC 0
#define IOV_MAX 64
#define SIGBUS 10
#define SIGUSR1 16
#define SIGUSR2 17
#define SIGALRM 14
#define SIGPIPE 13
#define SIGCHLD 20
#define SIGHUP 1
#define SIGKILL 9
#define SIGSTOP 19
#define SA_SIGINFO 1
#define SA_NODEFER 2
#define SA_RESETHAND 4
#define SA_ONSTACK 8
#define SIG_BLOCK 0
#define SIG_UNBLOCK 1
#define SIG_SETMASK 2
#define SI_USER 0

#ifndef _POSIX
typedef _sigset_t sigset_t;
#endif

typedef struct {
    int si_code;
    void *si_addr;
    pid_t si_pid;
    unsigned int si_uid;
} siginfo_t;

struct sigaction {
    void (*sa_handler)(int);
    void (*sa_sigaction)(int, siginfo_t *, void *);
    sigset_t sa_mask;
    int sa_flags;
};

static inline int sigemptyset(sigset_t *set) { *set = 0; return 0; }
static inline int sigfillset(sigset_t *set) { *set = (sigset_t)-1; return 0; }
static inline int sigaddset(sigset_t *set, int sig) { *set |= (sigset_t)1 << sig; return 0; }
static inline int sigdelset(sigset_t *set, int sig) { *set &= ~((sigset_t)1 << sig); return 0; }
#undef pthread_sigmask
static inline int pthread_sigmask(int how, const sigset_t *set, sigset_t *old)
{
    (void)how;
    (void)set;
    if (old) *old = 0;
    return 0;
}
#define sigprocmask pthread_sigmask

static inline int sigaction(int sig, const struct sigaction *action, struct sigaction *old)
{
    (void)old;
    if (action && !(action->sa_flags & SA_SIGINFO) &&
        (sig == SIGINT || sig == SIGTERM || sig == SIGBREAK ||
         sig == SIGABRT || sig == SIGSEGV || sig == SIGILL || sig == SIGFPE))
        return signal(sig, action->sa_handler) == SIG_ERR ? -1 : 0;
    return 0;
}

static inline int kill(pid_t pid, int sig)
{
    if (pid == getpid()) return raise(sig);
    errno = ESRCH;
    return -1;
}

static inline pid_t waitpid(pid_t pid, int *status, int options)
{
    (void)pid;
    (void)status;
    (void)options;
    errno = ECHILD;
    return -1;
}
#define WNOHANG 1
#define WIFEXITED(status) (!((status) & 0x7f))
#define WEXITSTATUS(status) (((status) >> 8) & 0xff)
#define WIFSIGNALED(status) (((status) & 0x7f) != 0)
#define WTERMSIG(status) ((status) & 0x7f)

static inline pid_t fork(void) { errno = ENOSYS; return -1; }
static inline pid_t setsid(void) { errno = ENOSYS; return -1; }
static inline int pipe(int fds[2]) { return qdSocketPair(fds); }

#define RTLD_LOCAL 0
#define RTLD_NOW 2
typedef struct { const char *dli_fname, *dli_sname; void *dli_fbase, *dli_saddr; } Dl_info;
static inline void *dlopen(const char *path, int mode) { (void)path; (void)mode; return NULL; }
static inline void *dlsym(void *handle, const char *name) { (void)handle; (void)name; return NULL; }
static inline int dlclose(void *handle) { (void)handle; return -1; }
static inline char *dlerror(void) { return "dynamic modules are unavailable in this build"; }
static inline int dladdr(const void *address, Dl_info *info) { (void)address; (void)info; return 0; }

#define LOG_PID 1
#define LOG_USER 8
#define LOG_LOCAL0 128
#define LOG_LOCAL1 136
#define LOG_LOCAL2 144
#define LOG_LOCAL3 152
#define LOG_LOCAL4 160
#define LOG_LOCAL5 168
#define LOG_LOCAL6 176
#define LOG_LOCAL7 184
#define LOG_NOWAIT 16
#define LOG_NDELAY 8
#define LOG_DEBUG 7
#define LOG_INFO 6
#define LOG_NOTICE 5
#define LOG_WARNING 4
static inline void openlog(const char *name, int options, int facility)
{ (void)name; (void)options; (void)facility; }
static inline void syslog(int priority, const char *format, ...)
{ (void)priority; (void)format; }

typedef uint64_t rlim_t;
struct rlimit { rlim_t rlim_cur, rlim_max; };
struct rusage { struct timeval ru_utime, ru_stime; long ru_maxrss, ru_nvcsw, ru_nivcsw; };
#define RLIMIT_NOFILE 0
#define RLIMIT_CORE 1
#define RUSAGE_SELF 0
#define RUSAGE_CHILDREN -1

struct utsname { char sysname[32], nodename[256], release[64], version[64], machine[32]; };
typedef struct { size_t gl_pathc; char **gl_pathv; } glob_t;
#define GLOB_NOMATCH 3
#define LOCK_EX 2
#define LOCK_NB 4
#define LOCK_UN 8
#define AF_LOCAL AF_UNIX
#define MAXPATHLEN 4096
#define ESOCKTNOSUPPORT EPROTONOSUPPORT
#define EPFNOSUPPORT EAFNOSUPPORT

struct group { unsigned int gr_gid; };
static inline struct group *getgrnam(const char *name) { (void)name; errno = ENOSYS; return NULL; }
static inline int chown(const char *path, int owner, int group)
{ (void)path; (void)owner; (void)group; errno = ENOSYS; return -1; }
static inline int fchmod(int fd, int mode) { (void)fd; (void)mode; return 0; }
#define PROT_READ 1
#define MAP_PRIVATE 1
#define MAP_ANON 2
#define ITIMER_REAL 0
struct itimerval { struct timeval it_interval, it_value; };
static inline int setitimer(int timer, const struct itimerval *value, struct itimerval *old)
{ (void)timer; (void)value; (void)old; errno = ENOSYS; return -1; }
static inline void *mmap(void *address, size_t length, int protection, int flags, int fd, off_t offset)
{
    (void)address; (void)protection; (void)flags; (void)fd; (void)offset;
    return VirtualAlloc(NULL, length, MEM_COMMIT | MEM_RESERVE, PAGE_READONLY);
}

struct qdPollFD { int fd; short events, revents; };

struct termios {
    DWORD win_mode;
    unsigned int c_iflag, c_oflag, c_cflag, c_lflag;
    unsigned char c_cc[2];
};
struct winsize { unsigned short ws_row, ws_col; };

#define TIOCGWINSZ 1
#define ECHO 1
#define ICANON 2
#define ISIG 4
#define IEXTEN 8
#define BRKINT 1
#define ICRNL 2
#define INPCK 4
#define ISTRIP 8
#define IXON 16
#define OPOST 1
#define CS8 1
#define VMIN 0
#define VTIME 1
#define TCSANOW 0
#define TCSAFLUSH 1

int qdFcntl(int fd, int command, ...);
int qdPoll(struct qdPollFD *fds, unsigned int size, int timeout);
int qdGetRLimit(int resource, struct rlimit *limit);
int qdSetRLimit(int resource, const struct rlimit *limit);
int qdGetRUsage(int who, struct rusage *usage);
int qdUname(struct utsname *name);
int qdGlob(const char *path, int flags, void *error, glob_t *matches);
void qdGlobFree(glob_t *matches);
long qdSysconf(int name);
int qdFlock(int fd, int operation);
void qdRandomBytes(unsigned char *bytes, size_t count);
int qdConsoleGetMode(int fd, struct termios *term);
int qdConsoleSetMode(int fd, int when, const struct termios *term);
int qdConsoleSize(int fd, int request, struct winsize *size);

static inline char *ctime_r(const time_t *now, char *out)
{ return ctime_s(out, 26, now) ? NULL : out; }
static inline struct tm *qdLocalTime(const time_t *now, struct tm *out)
{ return localtime_s(out, now) ? NULL : out; }

#ifndef MAX
#define MAX(a, b) ((a) > (b) ? (a) : (b))
#endif
#ifndef MIN
#define MIN(a, b) ((a) < (b) ? (a) : (b))
#endif

#ifndef _SC_PAGESIZE
#define _SC_PAGESIZE 1
#endif
#define _SC_PHYS_PAGES 2
#define _SC_NPROCESSORS_ONLN 3
#define _SC_CLK_TCK 4

#ifndef QD_WIN32_IMPLEMENTATION
#define fcntl qdFcntl
#define pollfd qdPollFD
#define poll qdPoll
#define getrlimit qdGetRLimit
#define setrlimit qdSetRLimit
#define getrusage qdGetRUsage
#define uname qdUname
#define glob qdGlob
#define globfree qdGlobFree
#define sysconf qdSysconf
#define flock qdFlock
#define tcgetattr qdConsoleGetMode
#define tcsetattr qdConsoleSetMode
#define ioctl qdConsoleSize
#define localtime_r qdLocalTime
#define link qdLink
#define bzero(buffer, length) memset((buffer), 0, (length))
#define random rand
#define srandom srand
#define strsignal(sig) "signal"
#define realpath(path, result) _fullpath(result, path, MAX_PATH)
#define strcasecmp _stricmp
#define strncasecmp _strnicmp
#define lstat stat
#define umask _umask
#define getuid() 0
#define geteuid() 0
#define getgid() 0
#define unsetenv(name) _putenv_s(name, "")
#endif

#endif
