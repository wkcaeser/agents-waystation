; Agents Waystation NSIS hooks.
;
; The Connector runs only while the app runs and is logged in, so the installer
; no longer registers a login autostart entry. The uninstall hook still removes
; entries created by older builds.
!macro NSIS_HOOK_POSTINSTALL
!macroend

!macro NSIS_HOOK_POSTUNINSTALL
  Delete "$APPDATA\Microsoft\Windows\Start Menu\Programs\Startup\Agents Waystation Connector.vbs"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "Agents Waystation"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "Agents Waystation Connector"
!macroend
