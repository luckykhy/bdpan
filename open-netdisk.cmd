@echo off
rem Open Baidu Netdisk (WebDAV mount, drive B:) in Explorer.
rem Ensures the drive is mapped first, so the shortcut still works
rem after a reboot if the persistent mapping was dropped.

net use B: http://127.0.0.1:5245/ /user:admin 798d01299f299be6819a /persistent:yes >nul 2>&1

if exist B:\ (
    start "" explorer.exe B:\
) else (
    echo [ERROR] B: is not mapped. Is the bdpan-webdav service running?
    echo Check with:  sc query bdpan-webdav
    pause
)
