package audit

import "time"

// SinkConfig describes one local or remote output. Path is a directory or
// bucket prefix for Parquet, a filename for JSONL.
type SinkConfig struct {
	ExtensionDir    string        `yaml:"-"`
	TempDir         string        `yaml:"-"`
	Type            string        `yaml:"type"`
	Path            string        `yaml:"path"`
	Endpoint        string        `yaml:"endpoint"`
	AccessKeyID     string        `yaml:"access_key_id"`
	SecretAccessKey string        `yaml:"secret_access_key"`
	Region          string        `yaml:"region"`
	URL             string        `yaml:"url"`
	Token           string        `yaml:"token"`
	Format          string        `yaml:"format"`
	BatchSize       int           `yaml:"batch_size"`
	FlushInterval   time.Duration `yaml:"flush_interval"`
}
