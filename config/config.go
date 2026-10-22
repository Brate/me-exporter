package config

import (
	"flag"
	"gopkg.in/yaml.v3"
	"log"
	"os"
	"sync"
)

var (
	MeUrl          string
	Hash           string
	ExporterConfig *Config

	authPath      = flag.String("auth.file", "./auth.yaml", "Path to auth.yaml file.")
	ListenAddress = flag.String("web.listen-address", ":10005", "Address on which to expose metrics and web interface.")

	// cfgMu guards ExporterConfig. SIGHUP replaces it while scrapes read it.
	cfgMu sync.RWMutex
)

type Config struct {
	Instances []AuthEntry `yaml:"auth"`
}

func LoadConfig() {
	_ = LoadYAML(*authPath)
}

func LoadYAML(path string) (err error) {
	file, err := os.ReadFile(path)

	if err != nil {
		log.Fatalf("Error reading file: %v", err)
		return
	}

	newConfig := &Config{}
	if err = yaml.Unmarshal(file, newConfig); err != nil {
		log.Fatalf("Error unmarshaling YAML: %v", err)
		return
	}

	cfgMu.Lock()
	ExporterConfig = newConfig
	cfgMu.Unlock()
	return
}

// FindAuth returns the auth entry for an instance. It is safe for concurrent use.
func FindAuth(instance string) *AuthEntry {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	if ExporterConfig == nil {
		return nil
	}
	return ExporterConfig.FindAuthByInstance(instance)
}

func (c *Config) FindAuthByInstance(instance string) *AuthEntry {
	for _, inst := range c.Instances {
		if inst.Instance == instance {
			return &inst
		}
	}
	return nil
}
