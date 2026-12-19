$ErrorActionPreference = 'Stop'
$priorCGO = $env:CGO_ENABLED
$priorOS = $env:GOOS
$priorArch = $env:GOARCH
Push-Location $PSScriptRoot

cd ../frontend
pnpm install
pnpm build --outDir ../backend/internal/api/static --emptyOutDir
cd ../backend
New-Item -ItemType Directory -Force -Path ../bin
$env:CGO_ENABLED = '0'
$env:GOOS = 'linux'
$env:GOARCH = 'amd64'
go build -trimpath -ldflags '-s -w' -o ../bin/simple-ops-linux-amd64 .

$env:CGO_ENABLED = $priorCGO
$env:GOOS = $priorOS
$env:GOARCH = $priorArch
Pop-Location
