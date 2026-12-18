package standalone

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/pokt-network/pocket-relay-miner/miner"
	"github.com/pokt-network/pocket-relay-miner/relayer"
	"github.com/pokt-network/pocket-relay-miner/storage/pebblestore"
)

// The common sections, written once in a standalone file and once per side in
// the two files of the relayer and miner subcommands.
const commonYAML = `pocket_node:
  query_node_rpc_url: "https://rpc.example.com"
  query_node_grpc_url: "grpc.example.com:443"
  chain_id: "pocket-lego-testnet"
  grpc_insecure: false
keys:
  keys_file: "/keys/supplier-keys.yaml"
logging:
  level: "debug"
  format: "json"
metrics:
  enabled: true
  addr: "0.0.0.0:9090"
pprof:
  enabled: true
  addr: "127.0.0.1:6060"
`

const relayerOnlyYAML = `listen_addr: "0.0.0.0:8080"
services:
  my-service:
    validation_mode: eager
    default_backend: jsonrpc
    backends:
      jsonrpc:
        url: "http://backend.example.com:8545"
health_check:
  enabled: true
  addr: "0.0.0.0:8081"
`

const minerOnlyYAML = `block_time_seconds: 30
batch_size: 500
`

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n") + "\n"
}

const storageYAML = "storage:\n  path: \"/data/standalone\"\n"

func standaloneYAML() string {
	return commonYAML + storageYAML +
		"relayer:\n" + indent(relayerOnlyYAML+"redis:\n  batch_publish_interval_ms: 750\n") +
		"miner:\n" + indent(minerOnlyYAML+"redis:\n  claim_idle_timeout_ms: 90000\n")
}

// A standalone file gives each side exactly the config that side's own file
// gives it: the same parser runs on the same settings.
func TestParseConfig_GivesEachSideWhatItsOwnFileGives(t *testing.T) {
	got, err := ParseConfig([]byte(standaloneYAML()))
	require.NoError(t, err)

	wantRelayer, err := relayer.ParseConfigWithoutRedis([]byte(commonYAML + relayerOnlyYAML +
		"redis:\n  batch_publish_interval_ms: 750\n"))
	require.NoError(t, err)
	wantMiner, err := miner.ParseConfigWithoutRedis([]byte(commonYAML + minerOnlyYAML +
		"redis:\n  claim_idle_timeout_ms: 90000\n"))
	require.NoError(t, err)

	// Each side's own unknown-key list is discarded by design (it names lines
	// of an assembled document); unknown keys come from Warnings() below.
	// relayer.Config's other unexported field is its built pools, checked
	// through GetPool.
	ignore := cmpopts.IgnoreUnexported(relayer.Config{}, miner.Config{})
	require.Empty(t, cmp.Diff(wantRelayer, got.Relayer, ignore))
	require.Empty(t, cmp.Diff(wantMiner, got.Miner, ignore))
	require.NotNil(t, got.Relayer.GetPool("my-service", "jsonrpc"), "the relayer's backend pools are built")
	require.Equal(t, "0.0.0.0:9090", got.Metrics.Addr)
	require.True(t, got.PProf.Enabled)
	require.Equal(t, "debug", got.Logging.Level)
	require.Equal(t, "/data/standalone", got.Storage.Path)
	require.Empty(t, got.Warnings(), "the file is clean: chain_id at the top level is a miner key, not an unknown one")
}

func TestParseConfig_RefusesASettingWrittenTwice(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{
			name: "common section inside a side",
			yaml: strings.Replace(standaloneYAML(), "relayer:\n", "relayer:\n  keys:\n    keys_file: \"/other.yaml\"\n", 1),
			want: "relayer.keys is set at the top level",
		},
		{
			name: "a redis server inside a side",
			yaml: strings.Replace(standaloneYAML(), "claim_idle_timeout_ms: 90000", "claim_idle_timeout_ms: 90000\n    url: \"redis://other:6379\"", 1),
			want: "miner.redis.url: standalone connects to no Redis",
		},
		{
			name: "side key at the top level",
			yaml: "listen_addr: \"0.0.0.0:8080\"\n" + standaloneYAML(),
			want: `"listen_addr" is not a section of a standalone config`,
		},
		{
			name: "a redis section at the top level",
			yaml: "redis:\n  url: \"redis://redis:6379\"\n" + standaloneYAML(),
			want: "a standalone config has no redis section",
		},
		{
			name: "missing storage path",
			yaml: strings.Replace(standaloneYAML(), storageYAML, "", 1),
			want: "storage.path is required",
		},
		{
			name: "missing side",
			yaml: commonYAML + storageYAML + "relayer:\n" + indent(relayerOnlyYAML),
			want: "the miner: section is required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.yaml))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Unknown keys are found in the operator's file, at the line they are on there,
// not in the documents this package assembles for each side.
func TestParseConfig_ReportsUnknownKeysAtTheirLineInTheFile(t *testing.T) {
	doc := standaloneYAML()
	doc = strings.Replace(doc, "  batch_size: 500\n", "  batch_size: 500\n  bach_size: 1\n", 1)
	var line int
	for i, l := range strings.Split(doc, "\n") {
		if strings.Contains(l, "bach_size") {
			line = i + 1
		}
	}

	got, err := ParseConfig([]byte(doc))

	require.NoError(t, err, "an unknown key warns, it does not refuse")
	require.Len(t, got.Warnings(), 1)
	require.Contains(t, got.Warnings()[0], "bach_size")
	require.Contains(t, got.Warnings()[0], "line "+itoa(line))
}

func itoa(n int) string { return strconv.Itoa(n) }

// Where the file leaves a common section out, the process gets the defaults
// the miner subcommand would give it, not zero values: metrics on at :9092 and
// async logging.
func TestParseConfig_AnOmittedCommonSectionKeepsItsDefault(t *testing.T) {
	doc := `pocket_node:
  query_node_rpc_url: "https://rpc.example.com"
  query_node_grpc_url: "grpc.example.com:443"
  chain_id: "pocket-lego-testnet"
keys:
  keys_file: "/keys/supplier-keys.yaml"
` + storageYAML + `relayer:
` + indent(relayerOnlyYAML) + "miner:\n" + indent(minerOnlyYAML)

	got, err := ParseConfig([]byte(doc))
	require.NoError(t, err)

	defaults := miner.DefaultConfig()
	require.Equal(t, defaults.Metrics, got.Metrics)
	require.Equal(t, defaults.PProf, got.PProf)
	require.Equal(t, defaults.Logging, got.Logging)
	require.True(t, got.Metrics.Enabled, "premise: the miner default serves metrics")
	require.True(t, got.Logging.Async, "premise: the miner default logs asynchronously")
}

// The example the repository ships parses clean, with no unknown key.
func TestParseConfig_TheShippedExampleIsClean(t *testing.T) {
	got, err := LoadConfig("../config.standalone.example.yaml")
	require.NoError(t, err)
	require.Empty(t, got.Warnings())
	require.Equal(t, ":9092", got.Metrics.Addr)
	require.True(t, got.Logging.Async, "a logging section without async keeps the default")
}

// The inspect server is off unless asked for, listens on loopback by default
// when it is, and refuses any address another host could reach.
func TestParseConfig_InspectIsOffByDefaultAndLoopbackOnly(t *testing.T) {
	cfg, err := ParseConfig([]byte(standaloneYAML()))
	require.NoError(t, err)
	require.False(t, cfg.Inspect.Enabled)

	cfg, err = ParseConfig([]byte(standaloneYAML() + "inspect:\n  enabled: true\n"))
	require.NoError(t, err)
	require.Equal(t, InspectConfig{Enabled: true, Addr: DefaultInspectAddr}, cfg.Inspect)

	for _, addr := range []string{"127.0.0.1:9094", "[::1]:9094", "localhost:9094"} {
		cfg, err := ParseConfig([]byte(standaloneYAML() + "inspect:\n  enabled: true\n  addr: \"" + addr + "\"\n"))
		require.NoError(t, err, addr)
		require.Equal(t, addr, cfg.Inspect.Addr)
	}
	for _, addr := range []string{"0.0.0.0:9094", ":9094", "10.0.0.5:9094", "example.com:9094", "9094"} {
		_, err := ParseConfig([]byte(standaloneYAML() + "inspect:\n  enabled: true\n  addr: \"" + addr + "\"\n"))
		require.Error(t, err, addr)
		require.Contains(t, err.Error(), "inspect.addr", addr)
	}
	require.Empty(t, cfg.Warnings(), "inspect is a known section")
}

// storageWith is a standalone file whose storage section adds lines.
func storageWith(lines string) []byte {
	return []byte(commonYAML + storageYAML + lines +
		"relayer:\n" + indent(relayerOnlyYAML) + "miner:\n" + indent(minerOnlyYAML))
}

// The sweep runs every 30 minutes and the compaction every hour unless the
// file says otherwise; "off" turns only the manual compaction off.
func TestParseConfig_StorageIntervalsHaveDefaultsAndBounds(t *testing.T) {
	cfg, err := ParseConfig(storageWith(""))
	require.NoError(t, err)
	require.Equal(t, 30*time.Minute, cfg.Storage.SweepInterval.Duration)
	require.Equal(t, time.Hour, cfg.Storage.CompactionInterval.Duration)
	require.False(t, cfg.Storage.CompactionInterval.Off)
	require.Equal(t, pebblestore.DefaultSweepInterval, cfg.Storage.SweepInterval.Duration, "the store's own default")
	require.Equal(t, pebblestore.DefaultCompactionInterval, cfg.Storage.CompactionInterval.Duration, "the store's own default")

	cfg, err = ParseConfig(storageWith("  sweep_interval: \"10s\"\n  compaction_interval: \"24h\"\n"))
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, cfg.Storage.SweepInterval.Duration)
	require.Equal(t, 24*time.Hour, cfg.Storage.CompactionInterval.Duration)

	cfg, err = ParseConfig(storageWith("  compaction_interval: \"off\"\n"))
	require.NoError(t, err)
	require.True(t, cfg.Storage.CompactionInterval.Off)
	require.Empty(t, cfg.Warnings(), "both keys are known")

	cfg, err = ParseConfig(storageWith("  sweep_interval: \"2h\"\n"))
	require.NoError(t, err)
	require.Equal(t, 2*time.Hour, cfg.Storage.CompactionInterval.Duration, "an absent compaction interval never runs more often than the sweep")

	for _, lines := range []string{
		"  sweep_interval: 0\n",
		"  sweep_interval: \"0s\"\n",
		"  sweep_interval: 30\n",
		"  sweep_interval: \"9s\"\n",
		"  sweep_interval: \"25h\"\n",
		"  sweep_interval: \"off\"\n",
		"  sweep_interval: \"soon\"\n",
		"  compaction_interval: 0\n",
		"  compaction_interval: \"0s\"\n",
		"  compaction_interval: \"25h\"\n",
		"  sweep_interval: \"1h\"\n  compaction_interval: \"30m\"\n",
	} {
		_, err := ParseConfig(storageWith(lines))
		require.Error(t, err, lines)
		require.Contains(t, err.Error(), "_interval", lines)
	}
}

// The schema and the example files are what an operator reads to learn the
// storage intervals' defaults; they must say what the code does.
func TestStorageIntervals_SchemaAndExamplesMatchTheCode(t *testing.T) {
	data, err := os.ReadFile("../config.standalone.schema.yaml")
	require.NoError(t, err)
	var doc struct {
		Properties struct {
			Storage struct {
				Properties map[string]struct {
					Default string `yaml:"default"`
				} `yaml:"properties"`
			} `yaml:"storage"`
		} `yaml:"properties"`
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	for key, want := range map[string]time.Duration{
		"sweep_interval":      pebblestore.DefaultSweepInterval,
		"compaction_interval": pebblestore.DefaultCompactionInterval,
	} {
		got, err := time.ParseDuration(doc.Properties.Storage.Properties[key].Default)
		require.NoError(t, err, "config.standalone.schema.yaml declares no duration default for storage.%s", key)
		require.Equal(t, want, got, "config.standalone.schema.yaml advertises a storage.%s default the store does not use", key)
	}

	for _, path := range []string{
		"../config.standalone.example.yaml",
		"../examples/docker-compose/config/standalone.yaml",
		"../examples/host/standalone.yaml",
	} {
		cfg, err := LoadConfig(path)
		require.NoError(t, err, path)
		require.Empty(t, cfg.Warnings(), path)
		require.Equal(t, pebblestore.DefaultSweepInterval, cfg.Storage.SweepInterval.Duration, path)
		require.Equal(t, pebblestore.DefaultCompactionInterval, cfg.Storage.CompactionInterval.Duration, path)
		require.True(t, cfg.Storage.SweepInterval.set && cfg.Storage.CompactionInterval.set,
			"%s writes both keys, so an operator sees them", path)
	}
}
