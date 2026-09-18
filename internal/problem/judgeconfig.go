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
//	communication:             mode single_source|dual_source + interactor;
//	                           single_source additionally requires the harness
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
}

// JudgeChecker selects the comparison strategy.  Kind "default" is the
// worker's built-in comparison, "token" ignores all whitespace, and "testlib"
// compiles the provided testlib-compatible checker source.
type JudgeChecker struct {
	Kind   string      `json:"kind"`
	Source *JudgeAsset `json:"source,omitempty"`
}

// JudgeCommunication configures communication problems.  Mode
// "single_source" means one user submission containing two functions wired
// into the problem harness; "dual_source" means two submissions, each with
// its own main, talking through the interactor.
type JudgeCommunication struct {
	Mode    string      `json:"mode"`
	Harness *JudgeAsset `json:"harness,omitempty"`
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
	return config, nil
}

// ValidateJudgeConfig enforces the per-type judge configuration contract.
func ValidateJudgeConfig(typeCode string, config JudgeConfig) error {
	if config.Checker != nil {
		switch config.Checker.Kind {
		case "", "default", "token":
			if config.Checker.Source.NonEmpty() {
				return errors.New("checker.source is only valid with kind=testlib")
			}
		case "testlib":
			if err := config.Checker.Source.present(); err != nil {
				return fmt.Errorf("checker kind=testlib requires a source: %w", err)
			}
		default:
			return errors.New("checker.kind must be default, token or testlib")
		}
	}
	if config.Interactor.NonEmpty() {
		if err := config.Interactor.present(); err != nil {
			return fmt.Errorf("interactor: %w", err)
		}
	}
	if config.Communication != nil {
		switch config.Communication.Mode {
		case "single_source":
			if err := config.Communication.Harness.present(); err != nil {
				return fmt.Errorf("communication mode=single_source requires a harness: %w", err)
			}
		case "dual_source":
			if config.Communication.Harness != nil {
				return errors.New("communication harness is only valid with mode=single_source")
			}
		default:
			return errors.New("communication.mode must be single_source or dual_source")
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
		if !config.Wrap.Prepend.NonEmpty() && !config.Wrap.Append.NonEmpty() {
			return errors.New("wrap requires prepend, append or both")
		}
		if err := config.Wrap.Prepend.present(); err != nil {
			return fmt.Errorf("wrap.prepend: %w", err)
		}
		if err := config.Wrap.Append.present(); err != nil {
			return fmt.Errorf("wrap.append: %w", err)
		}
	}
	switch typeCode {
	case "traditional", "output_only":
		if config.Interactor.NonEmpty() || config.Communication != nil {
			return errors.New("interactor and communication are only valid for interactive/communication problems")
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
	default:
		return errors.New("unknown problem type")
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
