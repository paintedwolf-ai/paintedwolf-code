"""X11 window discovery and authoritative XRes ownership helpers for installed desktop cases."""
from .ownership import (
    APP_X11_SEARCH_ARGS,
    XRES_LOCAL_PID_HELPER,
    activate_x11_window_with_reason,
    active_x11_window,
    decode_stdout,
    descendant_pids,
    find_x11_class_window_ids,
    find_x11_window_ids,
    x11_point_in_window,
    x11_window_local_client_pid,
    x11_window_ownership_status,
)

__all__ = [
    'APP_X11_SEARCH_ARGS',
    'XRES_LOCAL_PID_HELPER',
    'activate_x11_window_with_reason',
    'active_x11_window',
    'decode_stdout',
    'descendant_pids',
    'find_x11_class_window_ids',
    'find_x11_window_ids',
    'x11_point_in_window',
    'x11_window_local_client_pid',
    'x11_window_ownership_status',
]
