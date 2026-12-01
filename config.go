package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urfave/cli/v3"
	"gopkg.in/yaml.v3"
)

// -----------------------------------------------------------------------------
// Config (endpoints.yaml)
// -----------------------------------------------------------------------------

// Endpoint is one entry in endpoints.yaml — a host that holds a reverse SSH
// tunnel to the bastion. From bastionhub's POV, endpoints are
// network-topology nodes; customer/role/principal metadata belongs upstream
// (e.g. in the gateway product's registry).
type Endpoint struct {
	Port int    `yaml:"port"`
	User string `yaml:"user"`
	// Identity (optional): path to SSH private key / cert to use when
	// authenticating to THIS endpoint's sshd (after ProxyJump). When set,
	// `bastionhub ssh` passes -i and IdentitiesOnly=yes so only this key is
	// offered (avoids MaxAuthTries blow-out from offering every key in ~/.ssh/).
	Identity    string `yaml:"identity,omitempty"`
	Description string `yaml:"description,omitempty"`
}

// Config is the whole endpoints.yaml.
type Config struct {
	BastionAlias string              `yaml:"bastion_alias"` // ProxyJump target; default "bastion"
	AdminAlias   string              `yaml:"admin_alias"`   // for status/admin queries; default "bastion-root"
	Endpoints    map[string]Endpoint `yaml:"endpoints"`
}

func configPath() string {
	if p := os.Getenv("BASTIONHUB_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "bastionhub", "endpoints.yaml")
}

func loadConfig() (*Config, error) {
	path := configPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no config at %s — run `bastionhub init` to create one", path)
		}
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	cfg := &Config{Endpoints: map[string]Endpoint{}}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if cfg.Endpoints == nil {
		// yaml.Unmarshal of `endpoints:` with no children (or only commented
		// children) overwrites the pre-initialized empty map with nil. Re-init.
		cfg.Endpoints = map[string]Endpoint{}
	}
	if cfg.BastionAlias == "" {
		cfg.BastionAlias = "bastion"
	}
	if cfg.AdminAlias == "" {
		cfg.AdminAlias = "bastion-root"
	}
	return cfg, nil
}

func saveConfig(cfg *Config) error {
	path := configPath()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	header := "# bastionhub endpoints registry. Managed by `bastionhub endpoint register/unregister` — hand-edits are fine but format matters.\n\n"
	return os.WriteFile(path, append([]byte(header), data...), 0o600)
}

func allocatePort(cfg *Config) (int, error) {
	used := map[int]bool{}
	for _, e := range cfg.Endpoints {
		used[e.Port] = true
	}
	for p := 12001; p <= 12099; p++ {
		if !used[p] {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port in 12001-12099")
}

func initCmd(_ context.Context, _ *cli.Command) error {
	path := configPath()
	if _, err := os.Stat(path); err == nil {
		return cli.Exit(fmt.Sprintf("config already exists at %s (refusing to overwrite)", path), 1)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	starter := `# bastionhub endpoints registry — see ../docs/

bastion_alias: bastion         # ProxyJump target for daily use
admin_alias: bastion-root      # for status/admin queries

endpoints:
  # Example — uncomment and adapt:
  # customer-001:
  #   port: 12001
  #   user: root
  #   description: "Example endpoint at customer site"
`
	if err := os.WriteFile(path, []byte(starter), 0o600); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Printf("Created %s — edit to add your endpoints, or use `bastionhub endpoint register`.\n", path)
	return nil
}
