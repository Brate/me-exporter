package config

type AuthEntry struct {
	Instance string `yaml:"instance"`
	Hash     string `yaml:"hash"`
	Url      string `yaml:"url"`
	// DisableKeepAlive opens a new connection for each request. Use it for
	// firmware that sends extra responses on idle connections.
	DisableKeepAlive bool `yaml:"disable_keep_alive"`
}
