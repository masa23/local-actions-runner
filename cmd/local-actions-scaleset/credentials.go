package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode"
)

func (cfg config) githubEnvironment() ([]string, error) {
	env := os.Environ()
	if cfg.GHTokenFile != "" {
		token, err := cfg.readGitHubToken()
		if err != nil {
			return nil, err
		}
		env = append(withoutGitHubCredentials(env), "GH_TOKEN="+token)
	}
	return append(env, "GH_DEBUG=", "GH_PROMPT_DISABLED=1"), nil
}

func (cfg config) readGitHubToken() (string, error) {
	const maxTokenSize = 4096
	file, err := os.OpenFile(cfg.GHTokenFile, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("gh_token_file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("gh_token_file: %w", err)
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || !ok || owner.Uid != uint32(os.Geteuid()) {
		return "", errors.New("gh_token_file must be a regular file owned by the runner account with no group or other access")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxTokenSize+1))
	if err != nil {
		return "", fmt.Errorf("read gh_token_file: %w", err)
	}
	token := strings.TrimRight(string(data), "\r\n")
	if len(data) > maxTokenSize || token == "" || strings.IndexFunc(token, unicode.IsSpace) >= 0 || strings.ContainsRune(token, 0) {
		return "", errors.New("gh_token_file must contain one non-empty token")
	}
	return token, nil
}

func withoutGitHubCredentials(env []string) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
			continue
		}
		result = append(result, entry)
	}
	return result
}
