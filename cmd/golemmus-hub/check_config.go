package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

type providerCheckResult struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	OK           bool     `json:"ok"`
	ModelsCount  int      `json:"models_count"`
	SampleModels []string `json:"sample_models,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type configCheckReport struct {
	Exists          bool                  `json:"exists"`
	Path            string                `json:"path"`
	DefaultProvider string                `json:"default_provider,omitempty"`
	Providers       []providerCheckResult `json:"providers"`
	Error           string                `json:"error,omitempty"`
}

func remoteConfigPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "golemmus", "config.yaml")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.ExpandEnv("$HOME")
	}
	return filepath.Join(home, ".config", "golemmus", "config.yaml")
}

func newCheckConfigCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "check-config",
		Short: "Check the hub's local config.yaml and test configured providers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			report := runCheckConfig(remoteConfigPath())
			return writeConfigCheckReport(cmd.OutOrStdout(), report, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output report as JSON")
	return cmd
}

func newTestProviderCommand() *cobra.Command {
	var asJSON bool
	var fromStdin bool
	var providerName string
	cmd := &cobra.Command{
		Use:   "test-provider",
		Short: "Test provider connectivity from the hub host",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var report configCheckReport
			if fromStdin {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("read candidate config from stdin: %w", err)
				}
				report = runCheckConfigBytes(data, "<stdin>", providerName)
			} else {
				report = runCheckConfigFiltered(remoteConfigPath(), providerName)
			}
			return writeConfigCheckReport(cmd.OutOrStdout(), report, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output report as JSON")
	cmd.Flags().BoolVar(&fromStdin, "stdin", false, "Read candidate config.yaml from stdin instead of the config file")
	cmd.Flags().StringVar(&providerName, "provider", "", "Test only the named provider")
	return cmd
}

func runCheckConfig(path string) configCheckReport {
	return runCheckConfigFiltered(path, "")
}

func runCheckConfigFiltered(path, filterProvider string) configCheckReport {
	report := configCheckReport{
		Path:      path,
		Providers: []providerCheckResult{},
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.Exists = false
			return report
		}
		report.Error = err.Error()
		return report
	}
	report = runCheckConfigBytes(data, path, filterProvider)
	report.Exists = true
	return report
}

func runCheckConfigBytes(data []byte, path, filterProvider string) configCheckReport {
	report := configCheckReport{
		Exists:    true,
		Path:      path,
		Providers: []providerCheckResult{},
	}
	cfg, err := config.LoadBytes(data)
	if err != nil {
		report.Error = err.Error()
		return report
	}
	report.DefaultProvider = cfg.DefaultProvider

	keys := make([]string, 0, len(cfg.Providers))
	for k := range cfg.Providers {
		if filterProvider != "" && k != filterProvider {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		p := cfg.Providers[key]
		report.Providers = append(report.Providers, probeSingleProvider(key, p))
	}
	return report
}

func probeSingleProvider(key string, p provider.ProviderConfig) providerCheckResult {
	pType := strings.TrimSpace(p.Type)
	if pType == "" {
		pType = "openai"
	}
	res := providerCheckResult{
		Name: key,
		Type: pType,
	}
	pt, ok := provider.Index.Get(pType)
	if !ok {
		res.Error = fmt.Sprintf("unsupported provider type %q", pType)
		return res
	}
	if err := pt.Ping(&p); err != nil {
		res.Error = err.Error()
		return res
	}
	models, err := pt.GetModelIds(&p)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.OK = true
	res.ModelsCount = len(models)
	if len(models) > 5 {
		res.SampleModels = models[:5]
	} else if len(models) > 0 {
		res.SampleModels = append([]string(nil), models...)
	}
	return res
}

func writeConfigCheckReport(w io.Writer, report configCheckReport, asJSON bool) error {
	if asJSON {
		encoded, err := json.Marshal(report)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(encoded))
		return err
	}
	if !report.Exists {
		_, err := fmt.Fprintf(w, "Config not found at %s\n", report.Path)
		return err
	}
	if report.Error != "" {
		_, err := fmt.Fprintf(w, "Config error (%s): %s\n", report.Path, report.Error)
		return err
	}
	for _, p := range report.Providers {
		status := "FAIL"
		detail := p.Error
		if p.OK {
			status = "OK"
			detail = fmt.Sprintf("%d models", p.ModelsCount)
		}
		if _, err := fmt.Fprintf(w, "%s (%s): %s — %s\n", p.Name, p.Type, status, detail); err != nil {
			return err
		}
	}
	return nil
}
