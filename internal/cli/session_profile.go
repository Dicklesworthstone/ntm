package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot"
)

// SessionProfile is the TOML-serializable spawn configuration stored in a profile.
type SessionProfile struct {
	CC        int    `toml:"cc,omitempty" json:"cc,omitempty"`
	Cod       int    `toml:"cod,omitempty" json:"cod,omitempty"`
	Gmi       int    `toml:"gmi,omitempty" json:"gmi,omitempty"`
	Agy       int    `toml:"agy,omitempty" json:"agy,omitempty"`
	Grok      int    `toml:"grok,omitempty" json:"grok,omitempty"`
	Ollama    int    `toml:"ollama,omitempty" json:"ollama,omitempty"`
	Cursor    int    `toml:"cursor,omitempty" json:"cursor,omitempty"`
	Windsurf  int    `toml:"windsurf,omitempty" json:"windsurf,omitempty"`
	Aider     int    `toml:"aider,omitempty" json:"aider,omitempty"`
	Opencode  int    `toml:"oc,omitempty" json:"oc,omitempty"`
	Omp       int    `toml:"omp,omitempty" json:"omp,omitempty"`
	Pi        int    `toml:"pi,omitempty" json:"pi,omitempty"`
	UserPane  *bool  `toml:"user_pane,omitempty" json:"user_pane,omitempty"`
	Prompt    string `toml:"prompt,omitempty" json:"prompt,omitempty"`
	InitFile  string `toml:"init_file,omitempty" json:"init_file,omitempty"`
	Safety    *bool  `toml:"safety,omitempty" json:"safety,omitempty"`
	Worktrees *bool  `toml:"worktrees,omitempty" json:"worktrees,omitempty"`
}

// SessionProfileListOutput is the robot response for --robot-profile-list.
type SessionProfileListOutput struct {
	Success  bool     `json:"success"`
	Profiles []string `json:"profiles"`
}

// SessionProfileShowOutput is the robot response for --robot-profile-show.
type SessionProfileShowOutput struct {
	Success bool           `json:"success"`
	Name    string         `json:"name"`
	Profile SessionProfile `json:"profile"`
}

func registerSessionProfileSchemas() {
	robot.MustRegisterSchemaCommand("profile_list", SessionProfileListOutput{})
	robot.MustRegisterSchemaCommand("profile_show", SessionProfileShowOutput{})
	robot.MustRegisterSchemaPagination("profile_list", robot.SchemaPaginationFlag{
		Reason: "bounded: locally saved session profiles (small catalog)",
	})
}

var validProfileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

func validateSessionProfileName(name string) error {
	if !validProfileName.MatchString(name) {
		return fmt.Errorf("invalid profile name %q: must be alphanumeric with hyphens/underscores", name)
	}
	return nil
}

func (p SessionProfile) Validate() error {
	counts := map[string]int{
		"cc":       p.CC,
		"cod":      p.Cod,
		"gmi":      p.Gmi,
		"agy":      p.Agy,
		"grok":     p.Grok,
		"ollama":   p.Ollama,
		"cursor":   p.Cursor,
		"windsurf": p.Windsurf,
		"aider":    p.Aider,
		"oc":       p.Opencode,
		"omp":      p.Omp,
		"pi":       p.Pi,
	}
	for name, count := range counts {
		if count < 0 {
			return fmt.Errorf("%s count cannot be negative", name)
		}
	}
	return nil
}

func decodeSessionProfile(name string, data []byte) (*SessionProfile, error) {
	var cfg SessionProfile
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("parsing profile %q: %w", name, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		fields := make([]string, 0, len(undecoded))
		for _, key := range undecoded {
			fields = append(fields, key.String())
		}
		sort.Strings(fields)
		return nil, fmt.Errorf("parsing profile %q: unknown field(s): %s", name, strings.Join(fields, ", "))
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid profile %q: %w", name, err)
	}
	return &cfg, nil
}

// sessionProfileDir returns the directory where profiles are stored.
func sessionProfileDir() string {
	return filepath.Join(selectedConfigDir(), "profiles")
}

// sessionProfileDirFunc allows tests to override the profile directory.
var sessionProfileDirFunc = sessionProfileDir

func sessionProfilePath(name string) string {
	return filepath.Join(sessionProfileDirFunc(), name+".toml")
}

func sessionProfilePathInDir(dir, name string) string {
	return filepath.Join(dir, name+".toml")
}

func validateSessionProfileDirPath(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat profiles directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("profiles directory must not be a symlink: %s", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("profiles path is not a directory: %s", dir)
	}
	return nil
}

func validateSessionProfileFilePath(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat profile file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("profile file must not be a symlink: %s", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("profile path is not a regular file: %s", path)
	}
	return nil
}

// SaveSessionProfile writes a profile to disk.
func SaveSessionProfile(name string, cfg SessionProfile) error {
	if err := validateSessionProfileName(name); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid profile %q: %w", name, err)
	}
	dir := sessionProfileDirFunc()
	if err := validateSessionProfileDirPath(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating profiles directory: %w", err)
	}
	if err := validateSessionProfileDirPath(dir); err != nil {
		return err
	}
	path := sessionProfilePathInDir(dir, name)
	if err := validateSessionProfileFilePath(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("creating profile file: %w", err)
	}
	enc := toml.NewEncoder(f)
	if err := enc.Encode(cfg); err != nil {
		_ = f.Close()
		return fmt.Errorf("encoding profile: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing profile file: %w", err)
	}
	return nil
}

func readSessionProfileData(name string) ([]byte, error) {
	if err := validateSessionProfileName(name); err != nil {
		return nil, err
	}
	dir := sessionProfileDirFunc()
	if err := validateSessionProfileDirPath(dir); err != nil {
		return nil, err
	}
	path := sessionProfilePathInDir(dir, name)
	if err := validateSessionProfileFilePath(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("profile %q not found", name)
		}
		return nil, fmt.Errorf("reading profile: %w", err)
	}
	return data, nil
}

// LoadSessionProfile reads a profile from disk.
func LoadSessionProfile(name string) (*SessionProfile, error) {
	data, err := readSessionProfileData(name)
	if err != nil {
		return nil, err
	}
	return decodeSessionProfile(name, data)
}

// ListSessionProfiles returns the names of all saved profiles (sorted).
func ListSessionProfiles() ([]string, error) {
	dir := sessionProfileDirFunc()
	if err := validateSessionProfileDirPath(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading profiles directory: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		if e.Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("profile file must not be a symlink: %s", filepath.Join(dir, e.Name()))
		}
		name := strings.TrimSuffix(e.Name(), ".toml")
		if err := validateSessionProfileName(name); err != nil {
			return nil, fmt.Errorf("invalid profile file %q: %w", e.Name(), err)
		}
		if _, err := LoadSessionProfile(name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// DeleteSessionProfile removes a profile from disk.
func DeleteSessionProfile(name string) error {
	if err := validateSessionProfileName(name); err != nil {
		return err
	}
	dir := sessionProfileDirFunc()
	if err := validateSessionProfileDirPath(dir); err != nil {
		return err
	}
	path := sessionProfilePathInDir(dir, name)
	if err := validateSessionProfileFilePath(path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("profile %q not found", name)
		}
		return fmt.Errorf("deleting profile: %w", err)
	}
	return nil
}

// newSessionProfileCmd creates the `ntm profile` subcommand with save/list/delete/show.
func newSessionProfileCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Manage session spawn profiles",
		Long:  "Save, list, and delete reusable spawn configurations as named profiles.",
	}

	cmd.AddCommand(newSessionProfileSaveCmd())
	cmd.AddCommand(newSessionProfileListCmd())
	cmd.AddCommand(newSessionProfileDeleteCmd())
	cmd.AddCommand(newSessionProfileShowCmd())

	return cmd
}

func newSessionProfileSaveCmd() *cobra.Command {
	var (
		cc, cod, gmi, agy, grokCount, ollamaCount int
		cursorCount, wsCount                      int
		aiderCount, ocCount, ompCount, piCount    int
		userPane, safety, wt                      bool
		prompt, initFile                          string
	)

	cmd := &cobra.Command{
		Use:   "save <name>",
		Short: "Save a spawn configuration as a named profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := args[0]
			cfg := SessionProfile{
				CC:       cc,
				Cod:      cod,
				Gmi:      gmi,
				Agy:      agy,
				Grok:     grokCount,
				Ollama:   ollamaCount,
				Cursor:   cursorCount,
				Windsurf: wsCount,
				Aider:    aiderCount,
				Opencode: ocCount,
				Omp:      ompCount,
				Pi:       piCount,
			}
			if prompt != "" {
				cfg.Prompt = prompt
			}
			if initFile != "" {
				cfg.InitFile = initFile
			}
			if userPane {
				cfg.UserPane = &userPane
			}
			if safety {
				cfg.Safety = &safety
			}
			if wt {
				cfg.Worktrees = &wt
			}
			if err := SaveSessionProfile(name, cfg); err != nil {
				return err
			}
			fmt.Printf("Profile %q saved to %s\n", name, sessionProfilePath(name))
			return nil
		},
	}

	cmd.Flags().IntVar(&cc, "cc", 0, "Number of Claude agents")
	cmd.Flags().IntVar(&cod, "cod", 0, "Number of Codex agents")
	cmd.Flags().IntVar(&gmi, "gmi", 0, "Number of Gemini agents")
	cmd.Flags().IntVar(&agy, "agy", 0, "Number of Antigravity agents")
	cmd.Flags().IntVar(&grokCount, "grok", 0, "Number of Grok Build agents")
	cmd.Flags().IntVar(&ollamaCount, "ollama", 0, "Number of Ollama agents")
	cmd.Flags().IntVar(&cursorCount, "cursor", 0, "Number of Cursor agents")
	cmd.Flags().IntVar(&wsCount, "windsurf", 0, "Number of Windsurf agents")
	cmd.Flags().IntVar(&aiderCount, "aider", 0, "Number of Aider agents")
	cmd.Flags().IntVar(&ocCount, "oc", 0, "Number of OpenCode agents")
	cmd.Flags().IntVar(&ompCount, "omp", 0, "Number of Oh My Pi (omp) agents")
	cmd.Flags().IntVar(&piCount, "pi", 0, "Number of Pi agents")
	cmd.Flags().BoolVar(&userPane, "user-pane", false, "Include user pane")
	cmd.Flags().BoolVar(&safety, "safety", false, "Enable safety mode")
	cmd.Flags().BoolVar(&wt, "worktrees", false, "Enable git worktree isolation")
	cmd.Flags().StringVar(&prompt, "prompt", "", "Default prompt text")
	cmd.Flags().StringVar(&initFile, "init-file", "", "Path to init prompt file")

	return cmd
}

func newSessionProfileListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List saved profiles",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			names, err := ListSessionProfiles()
			if err != nil {
				return err
			}
			if len(names) == 0 {
				fmt.Println("No profiles saved.")
				return nil
			}
			for _, name := range names {
				fmt.Println(name)
			}
			return nil
		},
	}
}

func newSessionProfileDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a saved profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := DeleteSessionProfile(args[0]); err != nil {
				return err
			}
			fmt.Printf("Profile %q deleted.\n", args[0])
			return nil
		},
	}
}

func newSessionProfileShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Show a saved profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			data, err := readSessionProfileData(args[0])
			if err != nil {
				return err
			}
			if _, err := decodeSessionProfile(args[0], data); err != nil {
				return err
			}
			fmt.Print(string(data))
			return nil
		},
	}
}

// printSessionProfileList outputs profile list as JSON for robot mode.
func printSessionProfileList() error {
	names, err := ListSessionProfiles()
	if err != nil {
		return err
	}
	if names == nil {
		names = []string{}
	}
	data, err := json.MarshalIndent(SessionProfileListOutput{Success: true, Profiles: names}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

// printSessionProfileShow outputs a single profile as JSON for robot mode.
func printSessionProfileShow(name string) error {
	cfg, err := LoadSessionProfile(name)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(SessionProfileShowOutput{Success: true, Name: name, Profile: *cfg}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

// ApplySessionProfileToSpawnOptions merges a loaded profile into SpawnOptions.
// Explicit flags override profile values (non-zero values in opts win).
func ApplySessionProfileToSpawnOptions(opts *SpawnOptions, profile *SessionProfile) {
	if opts == nil || profile == nil {
		return
	}
	hasExplicitAgents := len(opts.Agents) > 0
	if hasExplicitAgents {
		recomputeSpawnAgentCounts(opts)
	}
	var addedSpecs AgentSpecs
	applyCount := func(dst *int, profileCount int, agentType AgentType) {
		if *dst == 0 && profileCount > 0 {
			*dst = profileCount
			if hasExplicitAgents {
				addedSpecs = append(addedSpecs, AgentSpec{Type: agentType, Count: profileCount})
			}
		}
	}
	applyCount(&opts.CCCount, profile.CC, AgentTypeClaude)
	applyCount(&opts.CodCount, profile.Cod, AgentTypeCodex)
	applyCount(&opts.GmiCount, profile.Gmi, AgentTypeGemini)
	applyCount(&opts.AgyCount, profile.Agy, AgentTypeAntigravity)
	applyCount(&opts.GrokCount, profile.Grok, AgentTypeGrok)
	applyCount(&opts.OllamaCount, profile.Ollama, AgentTypeOllama)
	applyCount(&opts.CursorCount, profile.Cursor, AgentTypeCursor)
	applyCount(&opts.WindsurfCount, profile.Windsurf, AgentTypeWindsurf)
	applyCount(&opts.AiderCount, profile.Aider, AgentTypeAider)
	applyCount(&opts.OpencodeCount, profile.Opencode, AgentTypeOpencode)
	applyCount(&opts.OmpCount, profile.Omp, AgentTypeOmp)
	applyCount(&opts.PiCount, profile.Pi, AgentTypePi)
	if len(addedSpecs) > 0 {
		opts.Agents = append(opts.Agents, addedSpecs.Flatten()...)
	}
	if profile.UserPane != nil && *profile.UserPane {
		opts.UserPane = true
	}
	if opts.Prompt == "" && profile.Prompt != "" {
		opts.Prompt = profile.Prompt
	}
	if opts.InitPrompt == "" && profile.InitFile != "" {
		data, err := readBoundedPromptFile(config.ExpandHome(profile.InitFile), "init file")
		if err == nil {
			opts.InitPrompt = strings.TrimSpace(string(data))
		}
	}
	if profile.Safety != nil && *profile.Safety {
		opts.Safety = true
	}
	if profile.Worktrees != nil && *profile.Worktrees {
		opts.UseWorktrees = true
	}
}
