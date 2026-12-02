@echo off
rem bdpan autostart: ensure the WebDAV server is running.
rem triggered at user logon via HKCU Run key "bdpan-webdav"
rem NOTE: the service "bdpan-webdav" (NSSM) usually owns the server;
rem this script starts a fallback instance only if port 5245 is not listening.
rem 2026-11-22 还原到 D:\Portable\1-code\bdpan（D:\Portable\bdpan 是指回的 junction），
rem 凭据目录经 junction 保持 D:\Portable\bdpan\service-home 不变。

set BDPAN_HOME=D:\Portable\bdpan\service-home

netstat -ano | findstr "127.0.0.1:5245" | findstr "LISTENING" >nul
if %ERRORLEVEL% == 0 goto end

start "" /min "D:\Portable\bdpan\bdpan.exe" webdav --addr 127.0.0.1:5245 --prefix /%%E7%%BD%%91%%E7%%9B%%98
timeout /t 6 /nobreak >nul

:end
rem Drive B: is now mounted by RaiDrive (which reads the server's WebDAV quota
rem and shows the real capacity). Windows' built-in MiniRedir (net use) mirrored
rem the local disk size instead, so the old "net use B:" remap was removed here.
exit /b 0
