#include <signal.h>
#include <sys/wait.h>

int fixture_waitid(idtype_t type, id_t child, int options, int *code, int *status)
{
    siginfo_t info = {0};
    int result = waitid(type, child, &info, options);
    if (result < 0 || info.si_pid == 0)
        return result;

    *code = info.si_code;
    *status = info.si_status;
    return 1;
}
