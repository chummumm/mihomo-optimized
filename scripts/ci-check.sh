#!/usr/bin/env bash
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
export GOTOOLCHAIN="${GOTOOLCHAIN:-local}"
export GOFLAGS="${GOFLAGS:--mod=readonly}"
export SKIP_INTEROP_TEST=1
export SKIP_CONCURRENT_TEST=1

case "${1:-test}" in
  test)
    python3 scripts/test-upstream-sync.py
    python3 scripts/test-release-build.py
    CGO_ENABLED=0 go test -tags with_gvisor -count=1 -timeout=5m \
      ./adapter ./adapter/inbound ./common/convert ./listener/inbound ./transport/snell ./common/arc/... ./common/lru/... ./common/net/... ./common/singleflight/... ./component/trie/... ./component/easytier/... ./component/fakeip/... ./component/dnsmessage/... ./component/dnsstats/... ./component/ipquality/... ./component/process/... ./component/resolver/... ./component/http/... ./component/resource/... ./component/geodata/... ./component/mmdb/... ./component/updater/... ./context/... ./dns/... ./listener/sing_tun/... ./transport/socks4/... ./transport/socks5/... \
      ./tunnel/... ./listener/socks/... ./listener/sing/... ./listener/anytls/... ./component/lanpreconnect/... ./rules/logic/... ./rules/provider/... ./adapter/provider/... ./config/... \
      ./hub/route/... ./hub/executor/... ./component/desktop/...
    CGO_ENABLED=0 go test -tags with_gvisor -count=1 -timeout=5m \
      . ./component/transparentproxy ./component/dialer ./listener ./listener/redir ./listener/tproxy
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m \
      . ./component/transparentproxy ./component/dialer ./listener ./listener/redir ./listener/sing_tun ./listener/tproxy
    CGO_ENABLED=0 go test -tags with_gvisor ./dns -run '^$' \
      -bench '^BenchmarkRedirHostFilter$' -benchmem -benchtime=200ms -count=1
    CGO_ENABLED=0 go test -tags with_gvisor ./component/dnsstats -run '^$' \
      -bench . -benchmem -benchtime=200ms -count=1
    CGO_ENABLED=0 go test -tags with_gvisor -count=1 -timeout=5m ./adapter/outbound \
      -run 'DNSObservability|DNSStatsIdentity|DirectDestination|EasyTier|LAN|ProxyTarget|TargetIPFamily'
    MIHOMO_EASYTIER_INTEGRATION=1 CGO_ENABLED=0 go test -tags with_gvisor \
      -count=1 -v -timeout=120s ./adapter/outbound \
      -run '^(TestEasyTierFirstDialWaitsForDelayedRelayRoute|TestLANEasyTierSubnetPreparesBeforeBusiness)$'
    MIHOMO_LAN_INTEGRATION=1 CGO_ENABLED=0 go test -tags with_gvisor \
      -count=1 -v -timeout=90s ./adapter/outbound \
      -run '^TestLANWireGuardNativePreparationBeforeBusiness$'
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m ./adapter/outboundgroup/...
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m ./component/dnsstats/... ./component/ipquality/...
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m ./common/net/... ./common/singleflight/...
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m \
      ./tunnel ./listener/socks ./listener/sing ./listener/anytls \
      -run 'TCPHandshake|Socks|SOCKS|Lazy|Handshake|AnyTLS'
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m \
      github.com/metacubex/sing-tun -run 'TCP|Handshake'
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m ./adapter/outbound \
      -run 'DNSObservability|DNSStatsIdentity|DirectDestination|EasyTier|LAN|ProxyTarget|TargetIPFamily'
    CGO_ENABLED=1 go test -race -tags with_gvisor -count=1 -timeout=5m \
      ./adapter ./adapter/provider/... ./common/arc/... ./common/lru/... ./component/trie/... ./component/easytier/... ./component/dnsmessage/... ./component/process/... ./component/resolver/... ./component/http/... ./component/resource/... ./component/geodata/... ./component/mmdb/... ./component/updater/... ./context/... ./dns/... \
      ./listener/sing_tun/... ./tunnel/... ./component/lanpreconnect/... ./rules/logic/... ./rules/provider/... \
      ./config/... ./hub/route/... ./hub/executor/... \
      -run 'EasyTier|DialBudget|TCPDial|TCPFirst|LAN|Desktop|ProxyForceIP|ProxyTarget|TargetIPFamily|AnswerIPFamily|ProxyProviderUpdateCallback|HealthCheck|TestProbe|DirectDestination|DNSOrderedDial|DNSStatsIdentity|AutomaticSchedule|UpgradeSchedule|StagedCoreVersionProbe|DNSRouting|DNSRuleRouting|DNSUpstream|DNSProxy|DNSDrop|DNSDirectProbe|DNSOptimization|DNSObservability|DNSClient|DNSDoT|DNSDoHLateCancellation|DNSQUICCancellation|DNSObservedOutbound|DNSMarker|SnapshotSampling|DNSResponseMode|DNSAnswerPolicy|DNSNegativeCache|DNSEarlyReply|SpeedCheck|DNSProbe|DualStack|CacheControl|ARCDelete|DNSPerf|DNSCandidate|DNSCachedTTL|ResolversClearCache|FlushDNSCache|DNSAnswerLifetime|DNSResolverDoesNotRestartTTL|DNSFallback|DNSIndependentDirectPool|CoreUpdater|UIUpdater|UIUpgrade|ConfigFile|ProcessLookup|RedirHostFilter|LRUClone|Unified|RuleUsage|RuleProvider|ResourceBootstrap|ResourceWrite|Fetcher|HTTPVehicleRejects|GeoCheck|GeoAutomatic|GeoConfigured|DatabaseUpdate|ASNUpdate'
    # A single green rerun cannot validate detached HTTP/2 dial shutdown.
    # Repeat the lifecycle barriers with different Go scheduler parallelism.
    for procs in 1 4; do
      GOMAXPROCS="$procs" CGO_ENABLED=1 go test -race -tags with_gvisor \
        -count=50 -timeout=5m ./dns ./tunnel \
        -run 'DNSRuleRoutingNative(CloseDuringEncryptedConstruction|H2CloseBeforeLateDialReturns|DashboardCloseDoesNotRetry)$|DNSRoutingNativeCanceledBootstrapDoesNotDial$|DNSProxyCanceledBootstrapDoesNotExchange$|DNSProxyCanceledLateSocketNeverWrites$'
    done
    ;;
  build)
    target=${2:?release target required (amd64/arm64 aliases remain supported)}
    output_dir=${3:?absolute output directory required}
    version=${4:?build version required}
    build_time=${5:?build time required}
    python3 scripts/release-build.py build "$target" "$output_dir" "$version" "$build_time"
    ;;
  *)
    printf 'Usage: %s test | build <target> <absolute-output-dir> <version> <ISO-time>\n' "$0" >&2
    exit 2
    ;;
esac
