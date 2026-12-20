#Requires -Version 7.4
[CmdletBinding()]
param([string]$Repository = (Join-Path $PSScriptRoot '../..'))

$ErrorActionPreference = 'Stop'
$repo = (Resolve-Path $Repository).Path
$id = [Guid]::NewGuid().ToString('n').Substring(0, 8)
$lab = Join-Path ([IO.Path]::GetTempPath()) "rt-expand-contract-$id"
$source = Join-Path $lab 'source'
$archive = Join-Path $lab 'source.zip'
$containers = [Collections.Generic.List[string]]::new()
$servers = [Collections.Generic.List[Diagnostics.Process]]::new()
$orders = [Collections.Generic.List[object]]::new()
$initialStock = 100
$jwtSecret = [Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(32))
$database = 'reliable_trade_drill'
$suffix = if ($IsWindows) { '.exe' } else { '' }
$replays = 0

function Invoke-Checked([string]$command, [string[]]$arguments) {
    & $command @arguments
    if ($LASTEXITCODE -ne 0) { throw "$command failed with exit code $LASTEXITCODE" }
}

function Assert-Equal($actual, $expected, [string]$description) {
    if ($actual -cne $expected) {
        throw "$description (expected '$expected', got '$actual')"
    }
}

function Build-App([string]$name, [string]$target) {
    $binary = Join-Path $lab "$name$suffix"
    Invoke-Checked go @('build', '-buildvcs=false', '-ldflags', "-X main.version=$name", '-o', $binary, $target)
    return $binary
}

function Start-Dependency([string]$name, [string]$image, [int]$port, [string[]]$options) {
    $container = "rt-expand-$id-$name"
    Invoke-Checked docker (@('run', '--rm', '-d', '--name', $container, '-p', "127.0.0.1::$port") + $options + @($image)) | Out-Null
    $containers.Add($container)
    $mapping = Invoke-Checked docker @('port', $container, "$port/tcp")
    $mappedPort = [regex]::Match($mapping, '^127\.0\.0\.1:(\d+)$')
    if (-not $mappedPort.Success) { throw "Unexpected port mapping: $mapping" }
    return @{ Name = $container; Port = [int]$mappedPort.Groups[1].Value }
}

function Invoke-Sql([string]$query) {
    Invoke-Checked docker @('exec', '-e', 'MYSQL_PWD=rt', $mysql.Name,
        'mysql', '--protocol=TCP', '--host=127.0.0.1', '-urt', '-N', '-B', "--database=$database", "--execute=$query")
}

function Wait-Until([scriptblock]$probe, [string]$description) {
    $deadline = [DateTime]::UtcNow.AddSeconds(90)
    do {
        if (& $probe) { return }
        Start-Sleep -Milliseconds 300
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Timed out waiting for $description"
}

function Start-App([string]$name, [string]$binary) {
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $listener.Start()
    try { $port = $listener.LocalEndpoint.Port } finally { $listener.Stop() }
    $processInfo = @{
        FilePath = $binary
        RedirectStandardOutput = Join-Path $lab "$name.stdout.log"
        RedirectStandardError = Join-Path $lab "$name.stderr.log"
        PassThru = $true
        Environment = @{ RT_HTTP_ADDR = "127.0.0.1:$port" }
    }
    if ($IsWindows) { $processInfo.WindowStyle = 'Hidden' }
    $process = Start-Process @processInfo
    $servers.Add($process)
    $url = "http://127.0.0.1:$port"
    Wait-Until {
        if ($process.HasExited) { throw "$name exited early. See its logs under $lab" }
        try {
            Invoke-RestMethod "$url/readyz" -TimeoutSec 2 -SkipHttpErrorCheck -StatusCodeVariable status | Out-Null
            return $status -eq 200
        } catch [System.Net.Http.HttpRequestException] {
            return $false
        }
    } $name
    $health = Invoke-RestMethod "$url/healthz" -TimeoutSec 3
    Assert-Equal $health.version $name 'HTTP server version'
    return @{ Url = $url; Process = $process }
}

function Stop-App($app) {
    if (-not $app.Process.HasExited) {
        $app.Process.Kill()
        $app.Process.WaitForExit()
    }
}

function To-Base64Url([byte[]]$bytes) {
    return [Convert]::ToBase64String($bytes).TrimEnd('=').Replace('+', '-').Replace('/', '_')
}

function New-Token([int]$tenant) {
    $utf8 = [Text.Encoding]::UTF8
    $header = To-Base64Url ($utf8.GetBytes('{"alg":"HS256","typ":"JWT"}'))
    $claims = @{ sub = "$tenant"; tid = $tenant; exp = [DateTimeOffset]::UtcNow.AddHours(1).ToUnixTimeSeconds() }
    $payload = To-Base64Url ($utf8.GetBytes(($claims | ConvertTo-Json -Compress)))
    $message = "$header.$payload"
    $signature = To-Base64Url ([Security.Cryptography.HMACSHA256]::HashData($utf8.GetBytes($jwtSecret), $utf8.GetBytes($message)))
    return "$message.$signature"
}

function Submit-Order($app, [int]$tenant, [string]$key, [int]$quantity, [int]$status) {
    $headers = @{ Authorization = "Bearer $(New-Token $tenant)"; 'Idempotency-Key' = $key }
    $body = @{ items = @(@{ sku = 'DRILL-SKU'; quantity = $quantity }) } | ConvertTo-Json -Depth 4 -Compress
    $response = Invoke-WebRequest "$($app.Url)/api/v1/orders" -Method Post -Headers $headers -ContentType 'application/json' -Body $body -TimeoutSec 10 -SkipHttpErrorCheck
    Assert-Equal ([int]$response.StatusCode) $status "$key HTTP status ($($response.Content))"
    $data = $response.Content | ConvertFrom-Json
    if ($status -eq 200) { Assert-Equal $response.Headers['Idempotent-Replayed'][0] 'true' "$key replay header" }
    if ($status -eq 422) { Assert-Equal $data.code 'IDEMPOTENCY_KEY_REUSED' "$key conflict code" }
    if ($status -ne 422) { Assert-Equal $data.total_amount (1000 * $quantity) "$key amount" }
    return $data.order_no
}

function Add-Order($app, [int]$tenant, [string]$key) {
    $number = Submit-Order $app $tenant $key 1 201
    if (-not $number) { throw "$key missing order number" }
    $order = @{ Tenant = $tenant; Key = $key; Number = $number }
    $orders.Add($order)
    return $order
}

function Check-Replay($app, $order) {
    $number = Submit-Order $app $order.Tenant $order.Key 1 200
    Assert-Equal $number $order.Number "$($order.Key) replay order number"
    Submit-Order $app $order.Tenant $order.Key 2 422 | Out-Null
    $script:replays++
}

function Assert-Schema([int]$version) {
    Assert-Equal (Invoke-Sql 'SELECT version, dirty FROM schema_migrations') "$version$([char]9)0" 'migration version and dirty flag'
}

function Assert-Reconciled {
    foreach ($tenant in 1, 2) {
        $count = @($orders | Where-Object { $_.Tenant -eq $tenant }).Count
        Assert-Equal (Invoke-Sql "SELECT COUNT(*) FROM orders WHERE tenant_id = $tenant") $count "tenant $tenant order count"
        Assert-Equal (Invoke-Sql "SELECT COUNT(*) FROM order_status_logs WHERE tenant_id = $tenant AND event = 'CREATE'") $count "tenant $tenant create count"
        $stock = "$($initialStock - $count)$([char]9)$count"
        Assert-Equal (Invoke-Sql "SELECT available, reserved FROM inventories WHERE tenant_id = $tenant") $stock "tenant $tenant stock"
    }
    & $reconcile -dry-run -strict
    if ($LASTEXITCODE -ne 0) { throw 'Reconciliation reported issues' }
}

function Fill-Fingerprints([int]$maxBatches = [int]::MaxValue) {
    $copied = 0
    $batch = 0
    do {
        # Preserve the order timestamp while copying its immutable fingerprint.
        $count = [int](Invoke-Sql 'UPDATE orders SET request_fingerprint = request_hash, updated_at = updated_at WHERE request_fingerprint IS NULL ORDER BY id LIMIT 5; SELECT ROW_COUNT();')
        $copied += $count
        $batch++
    } while ($count -gt 0 -and $batch -lt $maxBatches)
    return $copied
}

function Replace-Source([string]$file, [string]$old, [string]$new) {
    $contents = Get-Content -LiteralPath $file -Raw
    Assert-Equal ([regex]::Matches($contents, [regex]::Escape($old)).Count) 1 "patch anchor in $file"
    Set-Content -LiteralPath $file -Value $contents.Replace($old, $new) -NoNewline -Encoding utf8
}

New-Item -ItemType Directory -Path $source | Out-Null
Write-Host "Drill logs: $lab"
Invoke-Checked git @('-C', $repo, 'archive', '--format=zip', '-o', $archive, 'v0.3.0')
Expand-Archive -LiteralPath $archive -DestinationPath $source
Push-Location $source
try {
    # This script requires a child pwsh. Clear project settings inherited from the parent.
    Get-ChildItem Env:RT_* | Remove-Item
    $env:RT_APP_ENV = 'test'
    $env:RT_LOG_LEVEL = 'warn'
    $env:RT_AUTH_JWT_SECRET = $jwtSecret
    $env:RT_ORDER_PAY_TIMEOUT = '2h'
    $env:RT_CONFIG = Join-Path $lab 'config.yaml'
    Set-Content -LiteralPath $env:RT_CONFIG -Value 'metrics: { addr: "" }' -Encoding utf8

    $mysql = Start-Dependency 'mysql' 'mysql:8.4' 3306 @('-e', 'MYSQL_ROOT_PASSWORD=root',
        '-e', "MYSQL_DATABASE=$database", '-e', 'MYSQL_USER=rt', '-e', 'MYSQL_PASSWORD=rt')
    $redis = Start-Dependency 'redis' 'redis:7.4-alpine' 6379 @()
    $mq = Start-Dependency 'rabbitmq' 'rabbitmq:4.1-management-alpine' 5672 @('-e', 'RABBITMQ_DEFAULT_USER=rt',
        '-e', 'RABBITMQ_DEFAULT_PASS=rt')
    $env:RT_MYSQL_DSN = "rt:rt@tcp(127.0.0.1:$($mysql.Port))/$database" + '?parseTime=true&loc=UTC'
    $env:RT_REDIS_ADDR = "127.0.0.1:$($redis.Port)"
    $env:RT_RABBITMQ_URL = "amqp://rt:rt@127.0.0.1:$($mq.Port)/"

    $stableApp = Build-App 'v0.3.0' './cmd/server'
    $reconcile = Build-App 'reconcile' './cmd/reconcile'
    $migrate8 = Build-App 'migrate8' './cmd/migrate'

    $model = 'internal/order/model.go'
    $service = 'internal/order/service.go'
    $modelOriginal = Get-Content -LiteralPath $model -Raw
    $serviceOriginal = Get-Content -LiteralPath $service -Raw
    Replace-Source $model 'RequestHash    string' ("RequestHash    string" + [Environment]::NewLine + "RequestFingerprint *string")
    Replace-Source $service 'RequestHash: hash,' 'RequestHash: hash, RequestFingerprint: &hash,'
    Replace-Source $service 'if o.RequestHash != hash || o.UserID != in.UserID {' (@(
        'storedHash := o.RequestHash',
        "`tif o.RequestFingerprint != nil { storedHash = *o.RequestFingerprint }",
        "`tif storedHash != hash || o.UserID != in.UserID {"
    ) -join [Environment]::NewLine)
    $dualApp = Build-App 'drill-dual' './cmd/server'

    Set-Content -LiteralPath 'migrations/000009_drill_expand.up.sql' -Encoding utf8 -Value @(
        '-- Drill only. The legacy writer may omit the nullable column.',
        'ALTER TABLE orders ADD COLUMN request_fingerprint CHAR(64) NULL, ALGORITHM=INSTANT;'
    )
    $migrate9 = Build-App 'migrate9' './cmd/migrate'

    Set-Content -LiteralPath $model -Value $modelOriginal -NoNewline -Encoding utf8
    Set-Content -LiteralPath $service -Value $serviceOriginal -NoNewline -Encoding utf8
    Replace-Source $model 'RequestHash    string' 'RequestHash    string `gorm:"column:request_fingerprint"`'
    $newApp = Build-App 'drill-new' './cmd/server'
    $contractApp = Build-App 'drill-contract' './cmd/server'

    Set-Content -LiteralPath 'migrations/000010_drill_contract.up.sql' -Encoding utf8 -Value @(
        '-- contract: both current and rollback builds use request_fingerprint.',
        'ALTER TABLE orders MODIFY COLUMN request_fingerprint CHAR(64) NOT NULL, DROP COLUMN request_hash;'
    )
    $migrate10 = Build-App 'migrate10' './cmd/migrate'

    Wait-Until {
        & docker exec -e MYSQL_PWD=rt $mysql.Name mysql '--protocol=TCP' '--host=127.0.0.1' -urt -N -B "--database=$database" '--execute=SELECT 1' 2>$null | Out-Null
        return $LASTEXITCODE -eq 0
    } 'MySQL client authentication'
    Wait-Until {
        & docker exec $mq.Name rabbitmq-diagnostics -q ping 2>$null | Out-Null
        return $LASTEXITCODE -eq 0
    } 'RabbitMQ'
    Invoke-Sql 'SELECT VERSION()'
    Invoke-Checked $migrate8 @('up')
    Assert-Schema 8
    Invoke-Sql @"
INSERT INTO tenants (id, code, name) VALUES (1, 'drill-a', 'Drill A'), (2, 'drill-b', 'Drill B');
INSERT INTO users (id, tenant_id, email, password_hash) VALUES (1, 1, 'a@example.invalid', '!'), (2, 2, 'b@example.invalid', '!');
INSERT INTO products (id, tenant_id, sku, name, price_amount) VALUES (1, 1, 'DRILL-SKU', 'Drill SKU', 1000), (2, 2, 'DRILL-SKU', 'Drill SKU', 1000);
INSERT INTO inventories (tenant_id, product_id, available) VALUES (1, 1, $initialStock), (2, 2, $initialStock);
"@

    Write-Host 'Baseline: v0.3.0 on schema 8'
    $stable = Start-App 'v0.3.0' $stableApp
    foreach ($tenant in 1, 2) {
        foreach ($index in 1..6) { Add-Order $stable $tenant "baseline-$index" | Out-Null }
    }

    Invoke-Checked $migrate9 @('up')
    Assert-Schema 9
    Write-Host 'Expand: coexistence and resumable backfill on schema 9'
    $dual = Start-App 'drill-dual' $dualApp
    foreach ($tenant in 1, 2) {
        $legacyOrder = Add-Order $stable $tenant 'overlap-stable'
        Check-Replay $dual $legacyOrder
        $dualOrder = Add-Order $dual $tenant 'overlap-dual'
        Check-Replay $stable $dualOrder
    }
    Assert-Equal (Invoke-Sql 'SELECT COUNT(*) FROM orders WHERE request_fingerprint IS NULL') 14 'missing values before first backfill'
    Assert-Equal (Fill-Fingerprints -maxBatches 1) 5 'first backfill batch'
    Assert-Equal (Fill-Fingerprints) 9 'resumed backfill'
    Assert-Equal (Fill-Fingerprints) 0 'backfill retry'
    Assert-Equal (Invoke-Sql 'SELECT COUNT(*) FROM orders WHERE NOT (request_fingerprint <=> request_hash)') 0 'mismatched fingerprints'
    Assert-Reconciled

    # Application-only rollback. Keep the expanded schema and its committed data.
    Write-Host 'Rollback: v0.3.0 with schema 9 retained'
    Stop-App $dual
    Assert-Schema 9
    foreach ($order in $orders) { Check-Replay $stable $order }
    foreach ($tenant in 1, 2) { Add-Order $stable $tenant 'rollback-write' | Out-Null }
    Assert-Reconciled

    $dual = Start-App 'drill-dual' $dualApp
    Stop-App $stable
    Assert-Equal (Fill-Fingerprints) 2 'catch-up after legacy writes'
    Assert-Equal (Fill-Fingerprints) 0 'catch-up retry'
    Assert-Equal (Invoke-Sql 'SELECT COUNT(*) FROM orders WHERE NOT (request_fingerprint <=> request_hash)') 0 'cutover gate'

    Write-Host 'Cutover: switch reads and writes to request_fingerprint'
    $new = Start-App 'drill-new' $newApp
    foreach ($order in $orders) { Check-Replay $new $order }
    foreach ($tenant in 1, 2) { Check-Replay $dual (Add-Order $new $tenant 'new-only-write') }
    Assert-Equal (Invoke-Sql "SELECT COUNT(*) FROM orders WHERE request_hash = '' AND request_fingerprint IS NOT NULL") 2 'new-only writes'
    Stop-App $dual
    Assert-Equal (Invoke-Sql 'SELECT COUNT(*) FROM orders WHERE request_fingerprint IS NULL') 0 'contract gate'

    # The previous new-only build stays up across Contract and is the rollback target.
    Write-Host 'Contract: drop legacy column and verify the previous new-only build'
    Invoke-Checked $migrate10 @('up')
    Assert-Schema 10
    Assert-Equal (Invoke-Sql "SELECT CONCAT(column_name, ':', is_nullable) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'orders' AND column_name IN ('request_hash','request_fingerprint')") 'request_fingerprint:NO' 'contract columns'
    $contract = Start-App 'drill-contract' $contractApp
    foreach ($order in $orders) { Check-Replay $contract $order }
    foreach ($tenant in 1, 2) { Add-Order $contract $tenant 'contract-write' | Out-Null }
    Stop-App $contract
    Assert-Schema 10
    foreach ($order in $orders) { Check-Replay $new $order }
    foreach ($tenant in 1, 2) { Add-Order $new $tenant 'post-contract-rollback' | Out-Null }
    Assert-Reconciled
    Write-Host "PASS: $($orders.Count) orders, $replays idempotent replays and $replays payload conflicts, schema 8 -> 9 -> 10."
}
finally {
    Pop-Location
    foreach ($process in $servers) {
        if (-not $process.HasExited) {
            $process.Kill()
            $process.WaitForExit()
        }
        $process.Dispose()
    }
    foreach ($container in $containers) { & docker rm -f $container | Out-Null }
}
