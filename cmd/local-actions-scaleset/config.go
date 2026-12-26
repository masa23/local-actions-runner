package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

type config struct {
	Backend           string             `yaml:"backend"`
	MaxConcurrentJobs int                `yaml:"max_concurrent_jobs"`
	WorkDir           string             `yaml:"work_dir"`
	GHPath            string             `yaml:"gh_path"`
	GHTokenFile       string             `yaml:"gh_token_file"`
	Repositories      []repositoryConfig `yaml:"repositories"`
	Resources         struct {
		VCPUs     int `yaml:"vcpus"`
		MemoryMiB int `yaml:"memory_mib"`
	} `yaml:"resources"`
	Tart struct {
		BaseVM           string        `yaml:"base_vm"`
		ScriptPath       string        `yaml:"script_path"`
		VMTimeout        time.Duration `yaml:"vm_timeout"`
		RunnerVersion    string        `yaml:"runner_version"`
		RunnerSHA256     string        `yaml:"runner_sha256"`
		BlockedIPv4CIDRs []string      `yaml:"blocked_ipv4_cidrs"`
	} `yaml:"tart"`
	QEMU struct {
		BaseImage  string        `yaml:"base_image"`
		Firmware   string        `yaml:"firmware"`
		JobTimeout time.Duration `yaml:"job_timeout"`
	} `yaml:"qemu"`
}

type repositoryConfig struct {
	Repo     string   `yaml:"repo"`
	ScaleSet string   `yaml:"scale_set"`
	Labels   []string `yaml:"labels"`
}

var (
	localVMName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	tartRunnerVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	tartRunnerDigest  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const tartProvisionerCapability = "local-actions-tart-provisioner-v1\n"
const maxQEMUSlots = 4

func loadConfig(path, work string) (config, error) {
	cfg := config{Backend: "tart", MaxConcurrentJobs: 1, WorkDir: work, GHPath: "/opt/homebrew/bin/gh"}
	cfg.Tart.BaseVM = "gha-tahoe-base"
	cfg.Tart.VMTimeout = 7 * time.Hour
	if path == "" {
		if work == "" {
			return cfg, errors.New("work-dir is required without -config")
		}
		return cfg, nil
	}

	cfg.Resources.VCPUs = 12
	cfg.Resources.MemoryMiB = 8192
	cfg.QEMU.JobTimeout = 6 * time.Hour
	cfg.GHPath = ""
	file, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer file.Close()
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("decode runner configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return cfg, fmt.Errorf("decode runner configuration: %w", err)
		}
		return cfg, errors.New("runner configuration must contain one YAML document")
	}
	if cfg.Backend != "tart" && cfg.Backend != "qemu" {
		return cfg, errors.New("backend must be tart or qemu")
	}
	if cfg.Backend == "tart" && cfg.MaxConcurrentJobs != 1 {
		return cfg, errors.New("max_concurrent_jobs must be 1 for Tart")
	}
	if cfg.Backend == "qemu" && (cfg.MaxConcurrentJobs < 1 || cfg.MaxConcurrentJobs > maxQEMUSlots) {
		return cfg, fmt.Errorf("max_concurrent_jobs must be between 1 and %d for QEMU", maxQEMUSlots)
	}
	if !filepath.IsAbs(cfg.WorkDir) || strings.ContainsAny(cfg.WorkDir, ",\n\r") {
		return cfg, errors.New("work_dir must be an absolute path without commas or line breaks")
	}
	if cfg.Resources.VCPUs < 1 || cfg.Resources.MemoryMiB < 1 {
		return cfg, errors.New("resources.vcpus and resources.memory_mib must be positive")
	}
	if cfg.GHPath == "" {
		cfg.GHPath = "/opt/homebrew/bin/gh"
		if cfg.Backend == "qemu" {
			cfg.GHPath = "gh"
		}
	}
	if cfg.GHPath != "gh" && !filepath.IsAbs(cfg.GHPath) {
		return cfg, errors.New("gh_path must be gh or an absolute path")
	}
	if cfg.GHTokenFile != "" && !filepath.IsAbs(cfg.GHTokenFile) {
		return cfg, errors.New("gh_token_file must be an absolute path")
	}
	if cfg.Backend == "tart" && !localVMName.MatchString(cfg.Tart.BaseVM) {
		return cfg, errors.New("tart.base_vm must be a local VM name")
	}
	if cfg.Backend == "tart" && cfg.Tart.ScriptPath != "" && !filepath.IsAbs(cfg.Tart.ScriptPath) {
		return cfg, errors.New("tart.script_path must be an absolute path")
	}
	if cfg.Backend == "tart" {
		if cfg.Tart.VMTimeout <= 0 {
			return cfg, errors.New("tart.vm_timeout must be a positive duration")
		}
		if cfg.Tart.RunnerVersion != "" || cfg.Tart.RunnerSHA256 != "" {
			if !tartRunnerVersion.MatchString(cfg.Tart.RunnerVersion) || !tartRunnerDigest.MatchString(cfg.Tart.RunnerSHA256) {
				return cfg, errors.New("tart.runner_version and tart.runner_sha256 must be a version such as 2.339.1 and its 64-character lowercase SHA-256 digest")
			}
		}
		for i, entry := range cfg.Tart.BlockedIPv4CIDRs {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() || prefix.String() != entry {
				return cfg, fmt.Errorf("tart.blocked_ipv4_cidrs[%d] must be a canonical IPv4 network prefix", i)
			}
		}
	}
	if cfg.Backend == "qemu" {
		// Linux sun_path has 108 bytes, including a terminating NUL.
		if len(filepath.Join(cfg.WorkDir, "qemu-4294967295", "qmp.sock")) >= 108 {
			return cfg, errors.New("work_dir is too long for QEMU Unix sockets")
		}
		if cfg.QEMU.JobTimeout <= 0 {
			return cfg, errors.New("qemu.job_timeout must be a positive duration")
		}
		if !filepath.IsAbs(cfg.QEMU.BaseImage) {
			return cfg, errors.New("qemu.base_image must be an absolute path to a qcow2 file")
		}
		if cfg.QEMU.Firmware != "" && !filepath.IsAbs(cfg.QEMU.Firmware) {
			return cfg, errors.New("qemu.firmware must be an absolute path")
		}
	}
	if err := cfg.validateRepositories(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (cfg *config) validateRepositories() error {
	repos := make(map[string]struct{}, len(cfg.Repositories))
	for i := range cfg.Repositories {
		entry := &cfg.Repositories[i]
		if !repositoryName.MatchString(entry.Repo) {
			return fmt.Errorf("repositories[%d].repo must be owner/name", i)
		}
		key := strings.ToLower(entry.Repo)
		if _, exists := repos[key]; exists {
			return fmt.Errorf("duplicate repository %q", entry.Repo)
		}
		repos[key] = struct{}{}

		if entry.ScaleSet == "" {
			entry.ScaleSet = "local-mac-scale"
			if cfg.Backend == "qemu" {
				entry.ScaleSet = "local-linux-scale"
			}
		}
		if !localVMName.MatchString(entry.ScaleSet) {
			return fmt.Errorf("%s: scale_set must start with an alphanumeric character and contain only letters, numbers, periods, underscores or hyphens", entry.Repo)
		}
		labels := map[string]struct{}{strings.ToLower(entry.ScaleSet): {}}
		unique := entry.Labels[:0]
		for _, label := range entry.Labels {
			key := strings.ToLower(label)
			if label == "" || label != strings.TrimSpace(label) || strings.ContainsAny(label, ",\r\n") {
				return fmt.Errorf("%s: invalid runner label %q", entry.Repo, label)
			}
			if _, exists := labels[key]; !exists {
				labels[key] = struct{}{}
				unique = append(unique, label)
			}
		}
		entry.Labels = unique
	}
	return nil
}

func (cfg config) checkPlatform() error {
	if cfg.Backend == "qemu" {
		return cfg.checkQEMUPlatform()
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return errors.New("the Tart backend requires an Apple Silicon Mac")
	}
	if err := cfg.checkTartProvisionerCapabilities(context.Background()); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", "-p", cfg.tartScript(), "check")
	cmd.Env = cfg.tartEnvironment(withoutGitHubCredentials(os.Environ()))
	cmd.WaitDelay = 2 * time.Second
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("check Tart runtime: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (cfg config) checkTartProvisionerCapabilities(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/bin/bash", "-p", cfg.tartScript(), "capabilities")
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("check Tart provisioner capabilities: %w", ctxErr)
	}
	const updateMessage = "Tart provisioner must support the v1 capability protocol; update mac-runner.sh"
	if err != nil {
		return fmt.Errorf("%s: %w", updateMessage, err)
	}
	if string(output) != tartProvisionerCapability {
		return fmt.Errorf("%s: unexpected capabilities response", updateMessage)
	}
	return nil
}

func (cfg config) tartScript() string {
	if cfg.Tart.ScriptPath != "" {
		return cfg.Tart.ScriptPath
	}
	return filepath.Join(cfg.WorkDir, "mac-runner.sh")
}

func (cfg config) tartEnvironment(env []string) []string {
	return append(env,
		"LOCAL_ACTIONS_RUNNER_WORK_DIR="+cfg.WorkDir, "LOCAL_ACTIONS_BASE_VM="+cfg.Tart.BaseVM,
		"LOCAL_ACTIONS_GH_PATH="+cfg.GHPath, "LOCAL_ACTIONS_RUNNER_VERSION="+cfg.Tart.RunnerVersion,
		"LOCAL_ACTIONS_RUNNER_SHA256="+cfg.Tart.RunnerSHA256,
		"LOCAL_ACTIONS_TART_BLOCK_IPV4_CIDRS="+strings.Join(cfg.Tart.BlockedIPv4CIDRs, ","))
}

func (cfg config) checkRuntimePaths() error {
	info, err := os.Stat(cfg.WorkDir)
	if err != nil {
		return fmt.Errorf("work_dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("work_dir %q must be a directory", cfg.WorkDir)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("work_dir %q must be private to the runner account (chmod 0700)", cfg.WorkDir)
	}
	if cfg.GHTokenFile != "" {
		if _, err := cfg.readGitHubToken(); err != nil {
			return err
		}
	}
	if cfg.Backend == "tart" {
		script, err := os.OpenFile(cfg.tartScript(), os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return fmt.Errorf("Tart provisioner: %w", err)
		}
		defer script.Close()
		info, err := script.Stat()
		if err != nil {
			return fmt.Errorf("Tart provisioner: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Tart provisioner %q must be a regular file", cfg.tartScript())
		}
	}
	return nil
}

func (cfg *config) prepare() error {
	if err := cfg.checkRuntimePaths(); err != nil {
		return err
	}
	if err := cfg.checkPlatform(); err != nil {
		return err
	}
	path, err := exec.LookPath(cfg.GHPath)
	if err != nil {
		return err
	}
	cfg.GHPath = path
	return nil
}
