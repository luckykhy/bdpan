@echo off
rem bdpan autostart: ensure the WebDAV server is running.
rem triggered at user logon via HKCU Run key "bdpan-webdav"
rem NOTE: the service "bdpan-webdav" (NSSM) usually owns the server;
rem this script starts a fallback instance only if port 5245 is not listening.

netstat -ano | findstr "127.0.0.1:5245" | findstr "LISTENING" >nul
if %ERRORLEVEL% == 0 goto mount

start "" /min "D:\Portable\bdpan\bdpan.exe" webdav --addr 127.0.0.1:5245 --prefix /%%E7%%BD%%91%%E7%%9B%%98
timeout /t 6 /nobreak >nul

:mount
rem RaiDrive mounts the WebDAV share as Z: (its drive-letter list only offers
rem M:-Z:, so B: itself is not selectable). Wait for Z: at logon, then alias
rem B: to it with subst so the drive is reachable under the expected letter.
rem Windows' built-in MiniRedir (net use) is not used: it can only map the
rem server root and mirrors the local disk size instead of the real quota.
set tries=0
:wait
if exist "Z:\" goto map
set /a tries+=1
if %tries% GEQ 60 goto end
timeout /t 2 /nobreak >nul
goto wait

:map
subst B: Z:\
exit /b 0

:end
rem Z: never appeared (RaiDrive not logged in / not connected); B: stays free.
exit /b 0
