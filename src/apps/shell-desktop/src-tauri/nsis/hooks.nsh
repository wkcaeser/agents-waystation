; Agents Waystation NSIS hooks.
;
; The Connector runs only while the app runs and is logged in, so the installer
; no longer registers a login autostart entry. The uninstall hook still removes
; entries created by older builds.
!macro NSIS_HOOK_PREINSTALL
  ; The desktop app keeps its Connector sidecar running from the install
  ; directory, and an orphaned Connector can outlive a hard-killed app. Both
  ; hold the .exe files open, so an upgrade would fail with
  ; "Error opening file for writing"; stop them before extracting.
  DetailPrint "Stopping a running Agents Waystation"
  ExecWait '"$SYSDIR\taskkill.exe" /F /IM waystation-desktop.exe' $0
  ExecWait '"$SYSDIR\taskkill.exe" /F /IM waystation-connector.exe' $1
  ExecWait '"$SYSDIR\taskkill.exe" /F /IM waystation-connector-x86_64-pc-windows-msvc.exe' $2
  Sleep 500
!macroend

!macro NSIS_HOOK_PREUNINSTALL
  ; The uninstaller replaces the same files, so stop the processes first too.
  ExecWait '"$SYSDIR\taskkill.exe" /F /IM waystation-desktop.exe' $0
  ExecWait '"$SYSDIR\taskkill.exe" /F /IM waystation-connector.exe' $1
  Sleep 500
!macroend

!macro NSIS_HOOK_POSTINSTALL
!macroend

!macro NSIS_HOOK_POSTUNINSTALL
  Delete "$APPDATA\Microsoft\Windows\Start Menu\Programs\Startup\Agents Waystation Connector.vbs"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "Agents Waystation"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "Agents Waystation Connector"
!macroend
