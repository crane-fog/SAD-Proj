$ErrorActionPreference='Stop'
$priorCGO=$env:CGO_ENABLED
Push-Location $PSScriptRoot

cd ../frontend
pnpm install
pnpm build --outDir ../backend/internal/api/static --emptyOutDir
cd ../backend
New-Item -ItemType Directory -Force -Path ../bin
$env:CGO_ENABLED='0'
go build -trimpath -ldflags '-s -w' -o ../bin/simple-ops.exe .

$env:CGO_ENABLED=$priorCGO
Pop-Location
