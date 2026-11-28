<#
.SYNOPSIS
    Redis Operator development script - the PowerShell equivalent of the Makefile.

.DESCRIPTION
    Usage:
        .\dev.ps1 tidy        # resolve dependencies, write go.sum
        .\dev.ps1 build       # build bin\manager.exe
        .\dev.ps1 test        # run the unit tests
        .\dev.ps1 manifests   # regenerate the CRD and the RBAC with controller-gen
        .\dev.ps1 install     # install the CRD into the cluster
        .\dev.ps1 deploy      # deploy the operator into the cluster
        .\dev.ps1 run         # run the controller locally
        .\dev.ps1 docker-build -Image myrepo/redis-operator:v1

.NOTES
    This file is deliberately pure ASCII and carries a UTF-8 BOM.

    Windows PowerShell 5.1 decodes a script file without a BOM using the system
    ANSI code page (GBK/CP936 on a Chinese Windows). GBK is a greedy two byte
    decoder: it swallows the ASCII bytes that follow a multi byte sequence, so
    quotes and backslashes disappear and the parser dies with a confusing
    "unexpected token" error far away from the real cause.

    Keeping the script ASCII only makes that impossible, the BOM protects the
    file if somebody adds a non ASCII character later. Do not strip the BOM and
    do not add non ASCII characters without keeping the BOM.
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)]
    [ValidateSet('tidy', 'fmt', 'vet', 'build', 'test', 'generate', 'manifests',
        'install', 'uninstall', 'deploy', 'undeploy', 'run', 'docker-build',
        'sample', 'status', 'set-image', 'help')]
    [string]$Task = 'help',

    # Image used by docker-build and deploy.
    #
    # Empty means "do not touch the image of the deployment": the image field
    # of config/manager/manager.yaml is kept as it is. That is the normal case,
    # because the image points at a registry and the tag belongs to the
    # deployment definition, not to the deploy command.
    [string]$Image = ''
)

# Native commands (go, kubectl, docker) write progress and warnings to stderr.
# With ErrorActionPreference = Stop, Windows PowerShell 5.1 turns every one of
# those lines into a terminating error, so a harmless "go: downloading ..." would
# abort the whole script. The script checks the exit code of every command
# itself, so the errors are handled here instead.
$ErrorActionPreference = 'Continue'
Set-Location -Path $PSScriptRoot

# controller-gen versions to try, newest first.
#
# controller-tools v0.15.0 pulls golang.org/x/tools v0.20.0, and every x/tools
# release up to v0.25.0 fails to compile with Go 1.25 (golang/go#74462):
#
#   invalid array length -delta * delta (constant -256 of type int64)
#
# controller-tools v0.16.4 uses x/tools v0.26.0, which is the first release
# that builds with Go 1.25, and it still works with Go 1.22.
$ControllerToolsVersions = @('v0.16.4', 'v0.17.2', 'v0.15.0')
$Namespace = 'redis-operator-system'
$Deployment = 'redis-operator-controller-manager'

function Write-Step {
    param([string]$Message)
    Write-Host "==> $Message" -ForegroundColor Cyan
}

function Write-Success {
    param([string]$Message)
    Write-Host "OK  $Message" -ForegroundColor Green
}

function Get-GoBin {
    $gopath = (go env GOPATH).Trim()
    if (-not $gopath) { $gopath = Join-Path $env:USERPROFILE 'go' }
    return (Join-Path $gopath 'bin')
}

function Add-GoBinToPath {
    $bin = Get-GoBin
    if ($bin -and (Test-Path $bin) -and ($env:PATH -notlike "*$bin*")) {
        $env:PATH = "$bin;$env:PATH"
    }
    return $bin
}

function Get-Tool {
    param([string]$Name)
    Add-GoBinToPath | Out-Null
    $inBin = Join-Path (Get-GoBin) "$Name.exe"
    if (Test-Path $inBin) { return $inBin }
    $cmd = Get-Command $Name -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return $null
}

function Install-ControllerGen {
    $existing = Get-Tool 'controller-gen'
    if ($existing) { return $existing }

    $lastOutput = @()
    foreach ($version in $ControllerToolsVersions) {
        Write-Step "installing controller-gen $version"
        $lastOutput = go install "sigs.k8s.io/controller-tools/cmd/controller-gen@$version" 2>&1
        if ($LASTEXITCODE -eq 0) {
            $bin = Add-GoBinToPath
            $exe = Join-Path $bin 'controller-gen.exe'
            if (Test-Path $exe) { return $exe }
        }
        Write-Warning "controller-gen $version could not be built, trying the next version"
    }

    Write-Host ($lastOutput | Out-String) -ForegroundColor Red
    throw 'controller-gen could not be installed'
}

function Ensure-GoSum {
    # The go.sum file is not part of the source archive, it is created by
    # "go mod tidy". Without it every import fails with "missing go.sum entry".
    #
    # A copy is kept next to the project directory, so that extracting a new
    # archive does not throw it away again.
    $backup = Join-Path (Split-Path -Path $PSScriptRoot -Parent) 'redis-operator-go.sum.bak'

    if (-not (Test-Path 'go.sum')) {
        if (Test-Path $backup) {
            Write-Step 'go.sum is missing -> restoring the backup next to the project'
            Copy-Item -Path $backup -Destination 'go.sum' -Force
        } else {
            Write-Step 'go.sum is missing -> go mod tidy'
            go mod tidy
            if ($LASTEXITCODE -ne 0) { throw 'go mod tidy failed' }
        }
    }

    # The controller-gen needs the hashes of the go.mod files as well, they are
    # not part of a plain build.
    $null = go mod download 2>&1
    if ($LASTEXITCODE -ne 0) {
        Write-Warning 'go mod download failed, the go.sum may be incomplete'
    }

    if (Test-Path 'go.sum') {
        Copy-Item -Path 'go.sum' -Destination $backup -Force
    }
}

function Invoke-Go {
    param([string[]]$Arguments, [string]$FailureMessage)

    $output = & go @Arguments 2>&1
    $code = $LASTEXITCODE

    if ($code -ne 0 -and (($output | Out-String) -match 'missing go\.sum entry')) {
        Write-Step 'go.sum is incomplete -> go mod tidy and retry'
        go mod tidy
        if ($LASTEXITCODE -ne 0) { throw 'go mod tidy failed' }
        $output = & go @Arguments 2>&1
        $code = $LASTEXITCODE
    }

    if ($code -ne 0) {
        $output | ForEach-Object { Write-Host $_ }
        throw $FailureMessage
    }

    return $output
}

function Assert-ApiServer {
    # kubectl apply downloads the openapi schema from the API server to
    # validate the object. When the cluster is not running, every apply fails
    # with a confusing "failed to download openapi" error. Check first and say
    # what is actually wrong.
    Write-Step 'checking the Kubernetes API server'
    $out = kubectl version --request-timeout=10s 2>&1
    if ($LASTEXITCODE -ne 0) {
        Write-Host ($out | Out-String) -ForegroundColor Red
        throw ('the Kubernetes API server is not reachable. Is the cluster running? ' +
            'On Docker Desktop / Rancher Desktop the whole cluster stops with the runtime, ' +
            'so start it first. Then check with "docker ps", "kind get clusters" or ' +
            '"k3d cluster list" and restart the cluster if needed.')
    }
}

function Invoke-Kubectl {
    param([string[]]$Arguments)
    kubectl @Arguments
    if ($LASTEXITCODE -ne 0) { throw "kubectl $($Arguments -join ' ') failed" }
}

function Get-ModulePath {
    $m = Select-String -Path 'go.mod' -Pattern '^module\s+(\S+)' | Select-Object -First 1
    if (-not $m) { throw 'could not read the module path from go.mod' }
    return $m.Matches[0].Groups[1].Value
}

switch ($Task) {

    'tidy' {
        Write-Step 'go mod tidy'
        go mod tidy
        if ($LASTEXITCODE -ne 0) { throw 'go mod tidy failed' }
        Write-Success 'go.sum is up to date'
    }

    'fmt' {
        Write-Step 'go fmt'
        # gofmt itself refuses directories, go fmt walks the packages for us.
        go fmt ./...
        if ($LASTEXITCODE -ne 0) { throw 'go fmt failed' }
        Write-Success 'gofmt done (go fmt only prints the files it changed)'
    }

    'vet' {
        Write-Step 'go vet'
        Invoke-Go -Arguments @('vet', './...') -FailureMessage 'go vet failed' | Out-Null
        Write-Success 'go vet passed'
    }

    'build' {
        Write-Step 'go build'
        Ensure-GoSum
        New-Item -ItemType Directory -Force -Path 'bin' | Out-Null
        Invoke-Go -Arguments @('build', '-o', 'bin\manager.exe', '.\cmd\main.go') `
            -FailureMessage 'go build failed' | Out-Null
        Write-Success 'bin\manager.exe is ready'
    }

    'test' {
        Write-Step 'go test'
        Ensure-GoSum
        Invoke-Go -Arguments @('test', './...', '-coverprofile', 'cover.out') `
            -FailureMessage 'go test failed' | ForEach-Object { Write-Host $_ }
        Write-Success 'tests passed, see cover.out'
    }

    'generate' {
        Ensure-GoSum
        $cg = Install-ControllerGen
        $paths = "paths=$(Get-ModulePath)/..."
        Write-Step "controller-gen object (deepcopy) with $paths"
        # The arguments have to be quoted: PowerShell reads the colon of
        # "object:headerFile=..." as a drive separator.
        & $cg 'object:headerFile=hack/boilerplate.go.txt' $paths
        if ($LASTEXITCODE -ne 0) { throw 'controller-gen object failed' }
        Write-Success 'zz_generated.deepcopy.go is up to date'
    }

    'manifests' {
        Ensure-GoSum
        $cg = Install-ControllerGen
        # An import path is used on purpose, not "./...".
        #
        # controller-tools makes the path absolute with filepath.Abs() before it
        # checks whether the root ends in "...", and on Windows GetFullPathNameW
        # drops the trailing dots. The root is then treated as a single
        # directory and the generator only sees the root package:
        #
        #   -: no Go files in D:\redis-operator\redis-operator
        #
        # That is the upstream bug kubernetes-sigs/controller-tools#1484 (and
        # #823). An import path pattern loads every package on every platform.
        $paths = "paths=$(Get-ModulePath)/..."
        Write-Step "controller-gen crd + rbac with $paths"
        & $cg 'rbac:roleName=redis-operator-manager-role' 'crd' $paths 'output:crd:artifacts:config=config/crd/bases'
        if ($LASTEXITCODE -ne 0) { throw 'controller-gen failed' }
        Write-Success 'config/crd/bases and config/rbac/role.yaml are up to date'
    }

    'install' {
        Assert-ApiServer
        Write-Step 'installing the CRD'
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/crd/bases/')
        Write-Success 'CRD installed'
    }

    'uninstall' {
        Write-Step 'removing the CRD'
        Invoke-Kubectl -Arguments @('delete', '--ignore-not-found=true', '-f', 'config/crd/bases/')
        Write-Success 'CRD removed'
    }

    'deploy' {
        Assert-ApiServer
        Write-Step 'deploying CRD + namespace + RBAC + controller'
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/crd/bases/')
        # The namespace is defined in config/manager/manager.yaml, so the
        # manager has to be applied BEFORE the RBAC: the ServiceAccount in
        # config/rbac/ lives in the redis-operator-system namespace and the
        # API server rejects it with "namespaces ... not found" otherwise.
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/manager/manager.yaml')
        # -k and not -f: the directory contains a kustomization.yaml, which is
        # not a Kubernetes object. "kubectl apply -f config/rbac/" fails with
        # "no matches for kind Kustomization in version kustomize.config.k8s.io".
        Invoke-Kubectl -Arguments @('apply', '-k', 'config/rbac/')
        if ($Image) {
            Write-Step "setting the image to $Image"
            Invoke-Kubectl -Arguments @('-n', $Namespace, 'set', 'image',
                "deployment/$Deployment", "manager=$Image")
        } else {
            # No -Image given: keep the image of config/manager/manager.yaml.
            Write-Step 'keeping the image from config/manager/manager.yaml'
        }
        Invoke-Kubectl -Arguments @('-n', $Namespace, 'rollout', 'status',
            "deployment/$Deployment", '--timeout=120s')
        Write-Success 'deployment finished'
    }

    'undeploy' {
        Write-Step 'removing the controller and the CRD'
        Invoke-Kubectl -Arguments @('delete', '--ignore-not-found=true', '-f', 'config/manager/manager.yaml')
        Invoke-Kubectl -Arguments @('delete', '--ignore-not-found=true', '-k', 'config/rbac/')
        Invoke-Kubectl -Arguments @('delete', '--ignore-not-found=true', '-f', 'config/crd/bases/')
        Write-Success 'removed'
    }

    'run' {
        Write-Step 'running the controller locally (needs a working kubeconfig)'
        Ensure-GoSum
        go run .\cmd\main.go
    }

    'docker-build' {
        if (-not $Image) { $Image = 'redis-operator-controller-manager:latest' }
        Write-Step "docker build -t $Image ."
        docker build -t $Image .
        if ($LASTEXITCODE -ne 0) { throw 'docker build failed' }
        Write-Success "image $Image is ready"
    }

    'sample' {
        Write-Step 'applying the sample RedisCluster'
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/samples/cache_v1alpha1_rediscluster.yaml')
        Write-Success 'sample applied, watch it with: .\dev.ps1 status'
    }

    'status' {
        Write-Step 'cluster resources'
        Invoke-Kubectl -Arguments @('get', 'rediscluster', 'mycache')
        Invoke-Kubectl -Arguments @('get', 'pod', '-l', 'app.kubernetes.io/instance=mycache', '-o', 'wide')
        Invoke-Kubectl -Arguments @('get', 'svc', '-l', 'app.kubernetes.io/instance=mycache')
        Invoke-Kubectl -Arguments @('get', 'sts', '-l', 'app.kubernetes.io/instance=mycache')
        Write-Step 'replication state of the master'
        Invoke-Kubectl -Arguments @('exec', 'mycache-0', '--', 'redis-cli', '-p', '6379', 'info', 'replication')
    }

    'set-image' {
        # The patch is written to a file on purpose. Windows PowerShell 5.1
        # removes the double quotes of an inline JSON argument before it
        # reaches the native executable, so
        #
        #   kubectl patch ... -p '{"spec":{"image":"x"}}'
        #
        # arrives as {spec:{image:x}} and the API server rejects it with
        # "invalid character 's' looking for beginning of object key string".
        Write-Step "setting the image of the RedisCluster to $Image"
        $patch = @{ spec = @{ image = $Image } } | ConvertTo-Json -Compress
        $tmp = Join-Path $env:TEMP 'rediscluster-image-patch.json'
        Set-Content -Path $tmp -Value $patch -Encoding ascii
        Invoke-Kubectl -Arguments @('patch', 'rediscluster', 'mycache', '--type=merge', '--patch-file', $tmp)
        Write-Success "image set to $Image"
    }

    'demo' {
        Assert-ApiServer
        # Assumes that the controller is already running (.\dev.ps1 run in
        # another window), otherwise nothing will show up in the status.
        Ensure-GoSum
        Write-Step 'building the operator'
        Invoke-Go -Arguments @('build', '-o', 'bin\manager.exe', '.\cmd\main.go') `
            -FailureMessage 'go build failed' | Out-Null

        Write-Step 'installing the CRD and the RBAC'
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/crd/bases/')
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/rbac/')

        Write-Step 'applying the sample RedisCluster'
        Invoke-Kubectl -Arguments @('apply', '-f', 'config/samples/cache_v1alpha1_rediscluster.yaml')

        Write-Step 'waiting for the cluster to become ready (max 150s)'
        $phase = ''
        for ($i = 0; $i -lt 30; $i++) {
            Start-Sleep -Seconds 5
            $out = kubectl get rediscluster mycache -o jsonpath="{.status.phase}" 2>&1
            $phase = ($out | Select-Object -Last 1).ToString().Trim()
            if ($phase -eq 'Running') { break }
        }

        if ($phase -eq 'Running') {
            Write-Success 'the cluster is running'
        } else {
            Write-Warning "the phase is '$phase'. Check the pods (image pull?) and the operator log."
        }

        Invoke-Kubectl -Arguments @('get', 'rediscluster', 'mycache')
        Invoke-Kubectl -Arguments @('get', 'pod', '-l', 'app.kubernetes.io/instance=mycache', '-o', 'wide')
    }

    default {
        $help = @"
Redis Operator development script (Windows)

  .\dev.ps1 tidy          resolve dependencies, write go.sum
  .\dev.ps1 fmt           go fmt
  .\dev.ps1 vet           go vet
  .\dev.ps1 build         build bin\manager.exe
  .\dev.ps1 test          run the unit tests
  .\dev.ps1 generate      regenerate the deepcopy functions
  .\dev.ps1 manifests     regenerate the CRD and the RBAC
  .\dev.ps1 install       install the CRD
  .\dev.ps1 uninstall     remove the CRD
  .\dev.ps1 deploy        deploy the operator (-Image overrides the image of manager.yaml)
  .\dev.ps1 undeploy      remove the operator and the CRD
  .\dev.ps1 run           run the controller locally
  .\dev.ps1 docker-build  build the image (-Image picks the image name)
  .\dev.ps1 sample        apply the sample RedisCluster
  .\dev.ps1 status        show the resources and the replication state
  .\dev.ps1 set-image     set the redis image (-Image picks the image)

Makefile equivalents (Linux / macOS / WSL):
  make tidy | fmt | vet | build | test | generate | manifests | install | deploy | run | docker-build
"@
        Write-Host $help -ForegroundColor Cyan
    }
}
