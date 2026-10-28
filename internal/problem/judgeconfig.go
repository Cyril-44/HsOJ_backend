package problem

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// JudgeConfig is the typed view of Revision.TypeConfig.  Authors submit the
// JSON shape below; ParseJudgeConfig round-trips the stored map into this
// structure with unknown keys rejected, and ValidateJudgeConfig enforces the
// per-problem-type contract:
//
//	traditional / output_only: checker optional (built-in default when absent)
//	interactive:               interactor source required
//	communication:             mode single_source|dual_source|shared_source + interactor
//
// Every code asset (checker.cpp, interactor.cpp, harness, headers, wrap
// fragments) is authored inline (text) or as an uploaded file id; the judge
// pipeline materializes both into the object store before publishing a job.
type JudgeConfig struct {
	Checker       *JudgeChecker       `json:"checker,omitempty"`
	Interactor    *JudgeAsset         `json:"interactor,omitempty"`
	Communication *JudgeCommunication `json:"communication,omitempty"`
	Headers       []JudgeHeader       `json:"headers,omitempty"`
	Wrap          *JudgeWrap          `json:"wrap,omitempty"`
	// JudgeInInteractor：交互/通信题勾选后由 interactor.cpp 直接判题
	// （系统只喂 in / out1，interactor 以 quitp 给分）。
	JudgeInInteractor bool `json:"judgeInInteractor,omitempty"`
	// ScoreMax 是 quitp 分数上界（默认 1 = [0,1] 比例；可设 [0,x]，
	// 评测先折算成 [0,1] 再乘测试点分数）。
	ScoreMax float64 `json:"scoreMax,omitempty"`
	// FileIO redirects the submission's stdin/stdout to named files inside
	// the case sandbox (traditional problems only).
	FileIO *JudgeFileIO `json:"fileIO,omitempty"`
}

// JudgeFileIO names the case-sandbox files the program reads/writes instead
// of pipes.  Plain file names only — the worker stages them beside the run
// directory.
type JudgeFileIO struct {
	Input  string `json:"input"`
	Output string `json:"output"`
}

// JudgeChecker selects the comparison strategy.  Kind "default" is the
// worker's trailing-whitespace comparison, and "testlib"
// compiles the provided testlib-compatible checker source.
type JudgeChecker struct {
	Kind   string      `json:"kind"`
	Source *JudgeAsset `json:"source,omitempty"`
}

// JudgeCommunication configures communication problems.  Mode
// "single_source" runs one contestant process like an interactive problem.
// Other modes run A then B with one live interactor and independent streams.
// Interactors and optional wrappers for inactive modes remain revisioned.
type JudgeCommunication struct {
	Mode        string                `json:"mode"`
	Interactors map[string]JudgeAsset `json:"interactors,omitempty"`
	Harness     *JudgeAsset           `json:"harness,omitempty"`
	// Main/Partner 是双源通信题各自的编译包装片段（仅 dual_source 有效）。
	Main    *JudgeWrap `json:"main,omitempty"`
	Partner *JudgeWrap `json:"partner,omitempty"`
}

type JudgeHeader struct {
	Name   string     `json:"name"`
	Source JudgeAsset `json:"source"`
}

// JudgeWrap concatenates problem-provided fragments around the user source
// at compile time (prepend before, append after).
type JudgeWrap struct {
	Prepend *JudgeAsset `json:"prepend,omitempty"`
	Append  *JudgeAsset `json:"append,omitempty"`
}

// JudgeAsset is authored as inline text or an uploaded file id — exactly one.
type JudgeAsset struct {
	Text   string    `json:"text,omitempty"`
	FileID uuid.UUID `json:"fileId,omitempty"`
}

const maxJudgeAssetBytes = 1024 * 1024

var headerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// ParseJudgeConfig decodes the stored TypeConfig map into the typed
// configuration.  Unknown fields are rejected so typos fail at authoring
// time instead of being silently dropped before the worker sees them.
func ParseJudgeConfig(raw map[string]any) (JudgeConfig, error) {
	if raw == nil {
		return JudgeConfig{}, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return JudgeConfig{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var config JudgeConfig
	if err := decoder.Decode(&config); err != nil {
		return JudgeConfig{}, err
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return JudgeConfig{}, errors.New("typeConfig contains more than one JSON value")
	}
	if config.Checker != nil && config.Checker.Kind != "" && config.Checker.Kind != "default" && config.Checker.Kind != "testlib" {
		return JudgeConfig{}, errors.New("checker.kind must be default or testlib")
	}
	if config.Checker != nil && config.Checker.Source.NonEmpty() {
		config.Checker.Kind = "testlib"
	}
	return config, nil
}

// ValidateJudgeConfig enforces the per-type judge configuration contract.
func ValidateJudgeConfig(typeCode string, config JudgeConfig) error {
	if config.Checker != nil {
		switch config.Checker.Kind {
		case "", "default":
			if config.Checker.Source.NonEmpty() {
				return errors.New("checker.source is only valid with kind=testlib")
			}
		case "testlib":
			if err := config.Checker.Source.present(); err != nil {
				return fmt.Errorf("checker kind=testlib requires a source: %w", err)
			}
		default:
			return errors.New("checker.kind must be default or testlib")
		}
	}
	if config.Interactor.NonEmpty() {
		if err := config.Interactor.present(); err != nil {
			return fmt.Errorf("interactor: %w", err)
		}
	}
	if config.Communication != nil {
		switch config.Communication.Mode {
		case "single_source", "dual_source", "shared_source":
		default:
			return errors.New("communication.mode must be single_source, dual_source or shared_source")
		}
		if config.Communication.Harness != nil {
			if err := config.Communication.Harness.present(); err != nil {
				return fmt.Errorf("communication.harness: %w", err)
			}
		}
		for mode, interactor := range config.Communication.Interactors {
			switch mode {
			case "single_source", "dual_source", "shared_source":
			default:
				return errors.New("unknown communication interactor mode")
			}
			if err := interactor.present(); err != nil {
				return fmt.Errorf("communication.interactors.%s: %w", mode, err)
			}
		}
	}
	seenHeaders := map[string]struct{}{}
	for _, header := range config.Headers {
		if !headerNamePattern.MatchString(header.Name) {
			return errors.New("header name must be a plain file name")
		}
		if _, duplicate := seenHeaders[header.Name]; duplicate {
			return errors.New("header names must be unique")
		}
		seenHeaders[header.Name] = struct{}{}
		if err := header.Source.present(); err != nil {
			return fmt.Errorf("header %s: %w", header.Name, err)
		}
	}
	if config.Wrap != nil {
		// A wrap may legally carry only one side; present() runs on the
		// provided sides only, but an explicit empty part still fails.
		if config.Wrap.Prepend == nil && config.Wrap.Append == nil {
			return errors.New("wrap requires prepend, append or both")
		}
		if config.Wrap.Prepend != nil {
			if err := config.Wrap.Prepend.present(); err != nil {
				return fmt.Errorf("wrap.prepend: %w", err)
			}
		}
		if config.Wrap.Append != nil {
			if err := config.Wrap.Append.present(); err != nil {
				return fmt.Errorf("wrap.append: %w", err)
			}
		}
	}
	if config.JudgeInInteractor || config.ScoreMax != 0 {
		if typeCode != "interactive" && typeCode != "communication" {
			return errors.New("judgeInInteractor/scoreMax are only valid for interactive/communication problems")
		}
		if config.ScoreMax < 0 || config.ScoreMax > 1e9 {
			return errors.New("scoreMax must be a non-negative finite bound")
		}
	}
	if config.FileIO != nil {
		if typeCode != "traditional" {
			return errors.New("fileIO is only valid for traditional problems")
		}
		if err := validFileIOName(config.FileIO.Input); err != nil {
			return fmt.Errorf("fileIO.input: %w", err)
		}
		if err := validFileIOName(config.FileIO.Output); err != nil {
			return fmt.Errorf("fileIO.output: %w", err)
		}
	}
	switch typeCode {
	case "traditional", "output_only":
		if config.Interactor.NonEmpty() || config.Communication != nil {
			return errors.New("interactor and communication are only valid for interactive/communication problems")
		}
		if typeCode == "output_only" && (len(config.Headers) > 0 || config.Wrap != nil) {
			return errors.New("output-only problems are not compiled: headers and wrap are not supported")
		}
	case "interactive":
		if !config.Interactor.NonEmpty() {
			return errors.New("interactive problems require an interactor")
		}
		if config.Communication != nil {
			return errors.New("communication is only valid for communication problems")
		}
	case "communication":
		if !config.Interactor.NonEmpty() {
			return errors.New("communication problems require an interactor")
		}
		if config.Communication == nil {
			return errors.New("communication problems require a communication mode")
		}
		{
			for name, wrap := range map[string]*JudgeWrap{"main": config.Communication.Main, "partner": config.Communication.Partner} {
				if wrap == nil {
					continue
				}
				if wrap.Prepend == nil && wrap.Append == nil {
					return fmt.Errorf("communication.%s wrap requires prepend, append or both", name)
				}
				if err := wrap.Prepend.present(); wrap.Prepend != nil && err != nil {
					return fmt.Errorf("communication.%s wrap.prepend: %w", name, err)
				}
				if err := wrap.Append.present(); wrap.Append != nil && err != nil {
					return fmt.Errorf("communication.%s wrap.append: %w", name, err)
				}
			}
		}
	default:
		return errors.New("unknown problem type")
	}
	return nil
}

// validFileIOName accepts plain single-component file names only.
func validFileIOName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("file name is required")
	}
	if len(name) > 128 || strings.ContainsAny(name, "/\\\x00") || strings.Contains(name, "..") {
		return errors.New("must be a plain file name without path separators")
	}
	return nil
}

// present enforces "exactly one of text/fileId, within the size limit".  A
// nil receiver means "not configured" and is only an error where the slot is
// mandatory (the caller decides).
func (a *JudgeAsset) present() error {
	if a == nil {
		return errors.New("asset is required")
	}
	if (strings.TrimSpace(a.Text) != "") == (a.FileID != uuid.Nil) {
		return errors.New("asset must provide exactly one of text or fileId")
	}
	if a.FileID == uuid.Nil && len(a.Text) > maxJudgeAssetBytes {
		return errors.New("asset text exceeds 1 MiB; upload a file instead")
	}
	return nil
}

// NonEmpty reports whether the asset carries an actual value (used for
// optional slots where nil/zero means "not configured").
func (a *JudgeAsset) NonEmpty() bool {
	return a != nil && (strings.TrimSpace(a.Text) != "" || a.FileID != uuid.Nil)
}

// ---------------------------------------------------------------------------
// Reader projection
//
// Problem reads served to actors without edit rights must never expose the
// secret code assets (checker.cpp, interactor.cpp, harness, header/wrap
// sources or their file ids).  SubmissionConfig keeps only what the client
// needs to pick the submission form and render compile hints.

// SubmissionConfig is the safe projection of a revision's judge config.
type SubmissionConfig struct {
	FileIO        *JudgeFileIO       `json:"fileIO,omitempty"`
	Checker       *SubmissionChecker `json:"checker,omitempty"`
	Communication *SubmissionMode    `json:"communication,omitempty"`
	Headers       []string           `json:"headers,omitempty"`
	Wrap          *WrapPresence      `json:"wrap,omitempty"`
}

// SubmissionChecker exposes only the comparison strategy, never its source.
type SubmissionChecker struct {
	Kind string `json:"kind"`
}

// SubmissionMode exposes only the communication layout (which submission
// form to render), never the harness.
type SubmissionMode struct {
	Mode string `json:"mode"`
}

// WrapPresence reports which compile-time fragments wrap the user source.
type WrapPresence struct {
	Prepend bool `json:"prepend"`
	Append  bool `json:"append"`
}

// ProjectSubmissionConfig derives the reader projection from a stored
// TypeConfig.  Configs that fail to parse project to the zero value: the
// stored revision passed validation at write time, so a parse failure means
// foreign/legacy data that must not leak verbatim.
func ProjectSubmissionConfig(raw map[string]any) SubmissionConfig {
	config, err := ParseJudgeConfig(raw)
	if err != nil {
		return SubmissionConfig{}
	}
	projected := SubmissionConfig{}
	if config.FileIO != nil {
		fileIO := *config.FileIO
		projected.FileIO = &fileIO
	}
	if config.Checker != nil {
		kind := config.Checker.Kind
		if kind == "" {
			kind = "default"
		}
		projected.Checker = &SubmissionChecker{Kind: kind}
	}
	if config.Communication != nil {
		projected.Communication = &SubmissionMode{Mode: config.Communication.Mode}
	}
	for _, header := range config.Headers {
		projected.Headers = append(projected.Headers, header.Name)
	}
	if config.Wrap != nil {
		projected.Wrap = &WrapPresence{
			Prepend: config.Wrap.Prepend != nil,
			Append:  config.Wrap.Append != nil,
		}
	}
	return projected
}

// projectedTypeConfig renders the projection back into the revision shape
// (TypeConfig is a free-form map on the wire).
func projectedTypeConfig(raw map[string]any) map[string]any {
	encoded, err := json.Marshal(ProjectSubmissionConfig(raw))
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := json.Unmarshal(encoded, &out); err != nil {
		return map[string]any{}
	}
	return out
}
