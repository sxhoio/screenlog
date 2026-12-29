; Per-user installer, so that auto-update never needs elevation.
; Build: ISCC /DVersion=x.y.z /DSourceExe=path\ScreenLog.exe /DOutputDir=dir screenlog.iss

[Setup]
AppId={{8F3B1C52-6E0D-4B7A-9C41-2A7D5E9F1B30}
AppName=ScreenLog
AppVersion={#Version}
AppPublisher=sxhoio
AppPublisherURL=https://github.com/sxhoio/screenlog
DefaultDirName={localappdata}\Programs\ScreenLog
DisableDirPage=yes
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir={#OutputDir}
OutputBaseFilename=ScreenLog-Setup-{#Version}
UninstallDisplayIcon={app}\ScreenLog.exe
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
CloseApplications=force

[Languages]
Name: "zh"; MessagesFile: "ChineseSimplified.isl"

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; Flags: unchecked

[Files]
Source: "{#SourceExe}"; DestDir: "{app}"; DestName: "ScreenLog.exe"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\ScreenLog"; Filename: "{app}\ScreenLog.exe"
Name: "{autodesktop}\ScreenLog"; Filename: "{app}\ScreenLog.exe"; Tasks: desktopicon

[Run]
Filename: "{app}\ScreenLog.exe"; Description: "{cm:LaunchProgram,ScreenLog}"; Flags: nowait postinstall skipifsilent

[UninstallRun]
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM ScreenLog.exe"; Flags: runhidden; RunOnceId: "StopScreenLog"

[UninstallDelete]
Type: filesandordirs; Name: "{app}\.screenlog-update"
Type: files; Name: "{app}\ScreenLog.exe*"
