# Requires Java 17+ and OpenAPI Generator CLI 7.27.0
param([string]$Jar=$env:OPENAPI_GENERATOR_JAR,[string]$Java='java')
$ErrorActionPreference = 'Stop'
if (!$Jar) {
    $Jar = Join-Path (npm.cmd root -g) '@openapitools/openapi-generator-cli/versions/7.27.0.jar'
}
$Jar = (Resolve-Path $Jar).Path
$spec = Join-Path $PSScriptRoot '../api/openapi.yaml'
$staging = Join-Path ([IO.Path]::GetTempPath()) ("openapi-"+[guid]::NewGuid().ToString('N'))
$go = Join-Path $PSScriptRoot '../backend/internal/openapi'
$ts = Join-Path $PSScriptRoot '../frontend/src/api/models'
New-Item -ItemType Directory -Force $staging,$go,$ts | Out-Null
function Invoke-Generator {
    & $Java -jar $Jar @args
    if ($LASTEXITCODE) { throw "Generator failed: $LASTEXITCODE" }
}
Invoke-Generator validate -i $spec
$props = 'models,modelDocs=false,modelTests=false,supportingFiles'
Invoke-Generator generate -i $spec -o "$staging/go" -g go --global-property $props
Invoke-Generator generate -i $spec -o "$staging/ts" -g typescript-fetch -p 'withoutRuntimeChecks=true,modelPropertyNaming=original' --global-property $props
Copy-Item "$staging/go/model_*.go","$staging/go/utils.go" $go
Copy-Item "$staging/ts/models/index.ts" $ts
Write-Output "Generated DTOs. Intermediate files are in $staging."
