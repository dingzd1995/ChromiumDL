New-Item -ItemType Directory -Force -Path dist | Out-Null

@("windows","darwin","linux") | ForEach-Object {
    $env:GOOS=$_; $env:GOARCH="amd64"
    $ext = if ($_ -eq "windows") { ".exe" } else { "" }
    go build -o "dist/chromium_dl_$_$ext" main.go
    Write-Host "✓ $_"
}