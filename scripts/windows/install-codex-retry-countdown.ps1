param(
    [string]$ExtensionRoot = (Join-Path $env:USERPROFILE '.vscode\extensions\openai.chatgpt-26.1212.42035-win32-x64'),
    [switch]$Restore
)

$ErrorActionPreference = 'Stop'
$asset = Join-Path $ExtensionRoot 'webview\assets\async\825400.cff447cf50.js'
$originalHash = '8B9FF70C4C21CD27D231B39CCDC5200A1C75265971697148C014754989B40039'
$backup = "$asset.pre-countdown"
$encoding = [Text.UTF8Encoding]::new($false)
$component = @'
function cpaCooldownRemaining({item}) {
    const details = [item.additionalDetails, item.content].filter(v => typeof v === "string").join(" ");
    const match = /\bRetry at (\d{4}-\d{2}-\d{2}) (\d\d:\d\d:\d\d) UTC\+8\b/i.exec(details);
    const iso = /"retry_at"\s*:\s*"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d))"/.exec(details);
    const deadline = Date.parse(iso ? iso[1] : match ? match[1] + "T" + match[2] + "+08:00" : "");
    const remaining = () => Math.max(0, Math.ceil((deadline - Date.now()) / 1000));
    const [, refresh] = p.useState(0);
    p.useEffect(() => {
        if (!Number.isFinite(deadline) || remaining() === 0) return;
        const timer = setInterval(() => {
            refresh(n => n + 1);
            if (remaining() === 0) clearInterval(timer);
        }, 1000);
        return () => clearInterval(timer);
    }, [deadline]);
    const seconds = remaining();
    return seconds > 0 ? " (" + seconds + "s · " + (/^zh/i.test(navigator.language) ? "\u8ddd\u5efa\u8bae\u91cd\u8bd5" : "until suggested retry") + ")" : null;
}
'@
$marker = 'function n4(e){'
$target = 'text-codex-description/80",children:s}),f[10]=s'
$replacement = 'text-codex-description/80",children:[s,(0,a.jsx)(cpaCooldownRemaining,{item:v})]}),f[10]=s'
$source = $asset
if (Test-Path -LiteralPath $backup) { $source = $backup }
if ((Get-FileHash -LiteralPath $source).Hash -ne $originalHash) {
    throw 'Unsupported extension build or invalid backup.'
}
$original = [IO.File]::ReadAllText($source, $encoding)
$patched = $original.Replace($marker, "$component`n$marker").Replace($target, $replacement)
# Include the item in the React compiler cache key so fresh details reach the timer.
$patched = $patched.Replace('f[10]!==s?(l=', 'f[10]!==v?(l=').Replace(']}),f[10]=s,f[11]=l', ']}),f[10]=v,f[11]=l')
$current = [IO.File]::ReadAllText($asset, $encoding)
if ($current -cne $original -and $current -cne $patched) { throw 'Installed asset differs from both supported versions.' }
if ($Restore) { $desired = $original } else { $desired = $patched }
if ($current -ceq $desired) { Write-Output 'Already in requested state.'; return }
$temp = "$asset.$([Guid]::NewGuid()).tmp"
try {
    [IO.File]::WriteAllText($temp, $desired, $encoding)
    if (!(Test-Path -LiteralPath $backup)) { [IO.File]::Copy($asset, $backup, $false) }
    [IO.File]::Replace($temp, $asset, "$temp.previous")
    [IO.File]::Delete("$temp.previous")
} finally {
    if (Test-Path -LiteralPath $temp) { [IO.File]::Delete($temp) }
}
Write-Output 'Reload the VS Code window to use the selected version.'
