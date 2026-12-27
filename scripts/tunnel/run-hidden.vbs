' Runs ssh-tunnel.ts without a window and starts it again if it ever stops.
' Usage: wscript.exe //B //Nologo run-hidden.vbs <bun.exe> <config.json>
Set shell = CreateObject("WScript.Shell")
folder = CreateObject("Scripting.FileSystemObject").GetParentFolderName(WScript.ScriptFullName)
command = """" & WScript.Arguments(0) & """ """ & folder & "\ssh-tunnel.ts"" """ & WScript.Arguments(1) & """"
Do
    shell.Run command, 0, True
    WScript.Sleep 2000
Loop
