#include "win32.h"
#include "runtime.h"

static volatile LONG stop_requested;
static HANDLE database_lock = INVALID_HANDLE_VALUE;

static void fail(const char *message)
{
    fprintf(stderr, "Quasidock: %s\n", message);
    exit(1);
}

static char *utf8(const wchar_t *wide)
{
    int size = WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide, -1, NULL, 0, NULL, NULL);
    if (!size) fail("cannot encode Windows path as UTF-8");
    char *value = malloc(size);
    if (!value) fail("out of memory");
    if (!WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide, -1, value, size, NULL, NULL))
        fail("cannot encode Windows path as UTF-8");
    return value;
}

static wchar_t *get_environment(const wchar_t *name)
{
    SetLastError(ERROR_SUCCESS);
    DWORD size = GetEnvironmentVariableW(name, NULL, 0);
    if (!size) {
        DWORD error = GetLastError();
        if (error == ERROR_ENVVAR_NOT_FOUND || error == ERROR_SUCCESS) return NULL;
        fail("cannot read Windows environment");
    }
    wchar_t *value = malloc(size * sizeof(*value));
    if (!value) fail("out of memory");
    DWORD length = GetEnvironmentVariableW(name, value, size);
    if (!length || length >= size) fail("cannot read Windows environment");
    return value;
}

int qdDefaultPort(void)
{
    const char *value = getenv("QD_KV_PORT");
    if (!value) return 6379;
    unsigned int port = 0;
    for (const char *p = value; *p; p++) {
        if (*p < '0' || *p > '9' || port > 6553) fail("invalid Quasidock listener port");
        port = port * 10 + (unsigned int)(*p - '0');
    }
    if (!port || port > 65535) fail("invalid Quasidock listener port");
    return (int)port;
}

char *qdDefaultConfig(void)
{
    wchar_t *wide = get_environment(L"QD_KV_CONFIG");
    if (!wide) return NULL;
    DWORD attributes = GetFileAttributesW(wide);
    if (attributes == INVALID_FILE_ATTRIBUTES) {
        DWORD error = GetLastError();
        free(wide);
        if (error == ERROR_FILE_NOT_FOUND || error == ERROR_PATH_NOT_FOUND) return NULL;
        fail("cannot access the configuration file");
    }
    if (attributes & FILE_ATTRIBUTE_DIRECTORY) fail("configuration path names a directory");
    char *path = utf8(wide);
    free(wide);
    return path;
}

static BOOL WINAPI on_console_control(DWORD event)
{
    if (event != CTRL_C_EVENT && event != CTRL_BREAK_EVENT) return FALSE;
    InterlockedExchange(&stop_requested, 1);
    return TRUE;
}

int qdStopRequested(void)
{
    return InterlockedExchange(&stop_requested, 0) != 0;
}

void qdInitRuntime(void)
{
    if (qdNetworkInit() < 0) fail("cannot initialize Winsock");
    _set_fmode(_O_BINARY);
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
}

void qdStartServer(void)
{
    wchar_t *directory = get_environment(L"QD_KV_DATA");
    if (directory) {
        if (!CreateDirectoryW(directory, NULL) && GetLastError() != ERROR_ALREADY_EXISTS)
            fail("cannot create database directory");
        if (!SetCurrentDirectoryW(directory)) fail("cannot enter database directory");
        free(directory);
    }
    database_lock = CreateFileW(L".quasidock-db.lock", GENERIC_READ | GENERIC_WRITE, 0, NULL,
                               OPEN_ALWAYS, FILE_ATTRIBUTE_NORMAL, NULL);
    if (database_lock == INVALID_HANDLE_VALUE) {
        if (GetLastError() == ERROR_SHARING_VIOLATION) fail("database directory is in use");
        fail("cannot lock database directory");
    }
    if (!SetConsoleCtrlHandler(on_console_control, TRUE)) fail("cannot register console shutdown handler");
}
