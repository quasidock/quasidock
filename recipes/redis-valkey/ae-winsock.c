/* Included by ae.c. The backend's dense poll list contains only sockets. */
typedef struct aeApiState {
    WSAPOLLFD *poll;
    int *fds;
    int *index;
    int size;
    int count;
} aeApiState;

static aeApiState *qdApiCreate(int size)
{
    aeApiState *state = zmalloc(sizeof(*state));
    state->poll = zmalloc(size * sizeof(*state->poll));
    state->fds = zmalloc(size * sizeof(*state->fds));
    state->index = zmalloc(size * sizeof(*state->index));
    state->size = size;
    state->count = 0;
    for (int i = 0; i < size; i++) state->index[i] = -1;
    return state;
}

static int qdApiResize(aeApiState *state, int size)
{
    state->poll = zrealloc(state->poll, size * sizeof(*state->poll));
    state->fds = zrealloc(state->fds, size * sizeof(*state->fds));
    state->index = zrealloc(state->index, size * sizeof(*state->index));
    for (int i = state->size; i < size; i++) state->index[i] = -1;
    state->size = size;
    return 0;
}

static void qdApiFree(aeApiState *state)
{
    zfree(state->poll);
    zfree(state->fds);
    zfree(state->index);
    zfree(state);
}

static short poll_events(int mask)
{
    short events = 0;
    if (mask & AE_READABLE) events |= POLLRDNORM;
    if (mask & AE_WRITABLE) events |= POLLWRNORM;
    return events;
}

static int qdApiAddEvent(aeApiState *state, int fd, int mask)
{
    int index = state->index[fd];
    if (index < 0) {
        SOCKET handle = qdSocketHandle(fd);
        if (handle == INVALID_SOCKET) {
            errno = EBADF;
            return -1;
        }
        index = state->count++;
        state->index[fd] = index;
        state->fds[index] = fd;
        state->poll[index] = (WSAPOLLFD){.fd = handle};
    }
    state->poll[index].events |= poll_events(mask);
    return 0;
}

static void qdApiDelEvent(aeApiState *state, int fd, int mask)
{
    int index = state->index[fd];
    if (index < 0) return;
    state->poll[index].events &= ~poll_events(mask);
    if (state->poll[index].events) return;
    int last = --state->count;
    if (last != index) {
        state->poll[index] = state->poll[last];
        state->fds[index] = state->fds[last];
        state->index[state->fds[index]] = index;
    }
    state->index[fd] = -1;
}

static int qdApiPoll(aeApiState *state, aeFiredEvent *result, struct timeval *timeout)
{
    int64_t delay = timeout ? (int64_t)timeout->tv_sec * 1000 + (timeout->tv_usec + 999) / 1000 : -1;
    int milliseconds = delay > INT_MAX ? INT_MAX : (int)delay;
    if (!state->count) {
        Sleep(milliseconds < 0 ? INFINITE : (DWORD)milliseconds);
        return 0;
    }
    int ready = WSAPoll(state->poll, state->count, milliseconds);
    if (ready == SOCKET_ERROR) {
        errno = qdWinsockError(WSAGetLastError());
        return 0;
    }
    int fired = 0;
    for (int i = 0; i < state->count && ready > 0; i++) {
        short events = state->poll[i].revents;
        if (!events) continue;
        ready--;
        int mask = 0;
        if (events & POLLRDNORM) mask |= AE_READABLE;
        if (events & POLLWRNORM) mask |= AE_WRITABLE;
        if (events & (POLLERR | POLLHUP | POLLNVAL)) mask |= AE_READABLE | AE_WRITABLE;
        if (mask) result[fired++] = (aeFiredEvent){ .fd = state->fds[i], .mask = mask };
    }
    return fired;
}

#ifdef QD_VALKEY
#define aeApiCreate qdApiCreate
#define aeApiResize qdApiResize
#define aeApiFree qdApiFree

static int aeApiAddEvent(aeApiState *state, int fd, int old, int mask)
{ (void)old; return qdApiAddEvent(state, fd, mask); }
static void aeApiDelEvent(aeApiState *state, int fd, int old, int mask)
{ (void)old; qdApiDelEvent(state, fd, mask); }
static int aeApiPoll(aeApiState *state, aeFiredEvent *fired, aeFileEvent *events,
                     int size, int max_fd, struct timeval *timeout)
{
    (void)events;
    (void)size;
    (void)max_fd;
    return qdApiPoll(state, fired, timeout);
}
static int aeApiGetPollFd(aeApiState *state) { (void)state; return -1; }
#else
static int aeApiCreate(aeEventLoop *loop)
{ loop->apidata = qdApiCreate(loop->setsize); return 0; }
static int aeApiResize(aeEventLoop *loop, int size) { return qdApiResize(loop->apidata, size); }
static void aeApiFree(aeEventLoop *loop) { qdApiFree(loop->apidata); }
static int aeApiAddEvent(aeEventLoop *loop, int fd, int mask)
{ return qdApiAddEvent(loop->apidata, fd, mask); }
static void aeApiDelEvent(aeEventLoop *loop, int fd, int mask) { qdApiDelEvent(loop->apidata, fd, mask); }
static int aeApiPoll(aeEventLoop *loop, struct timeval *timeout)
{ return qdApiPoll(loop->apidata, loop->fired, timeout); }
#endif

static char *aeApiName(void)
{
    return "WSAPoll";
}
