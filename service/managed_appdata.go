package service

import (
	"context"
	"crypto/sha256"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/appdata"
	"github.com/compose-spec/compose-go/v2/types"
)

const parentBindApprovals = "/var/lib/recasaos-data-directories/parent-approvals"

type ParentBind struct {
	Service        string `json:"service"`
	Target         string `json:"target"`
	ReadOnly       bool   `json:"read_only"`
	PotentialWrite bool   `json:"potential_write"`
	Propagation    string `json:"propagation"`
	Recursive      string `json:"recursive"`
}

type ParentBindWarning struct {
	Digest string       `json:"digest"`
	Binds  []ParentBind `json:"binds"`
}

func (w *ParentBindWarning) Error() string {
	return "This application mounts all of /DATA, including other applications' data and personal files. Review access before continuing."
}

// parentBindDigest binds approval to the actual resolved project, generation,
// mount destinations and access modes. A new mount or changed write access
// needs its own confirmation. Other Compose settings need no repeated warning.
func parentBindDigest(app string, generation uint64, binds []ParentBind) string {
	ordered := slices.Clone(binds)
	slices.SortFunc(ordered, func(a, b ParentBind) int {
		ab, _ := stdjson.Marshal(a)
		bb, _ := stdjson.Marshal(b)
		return strings.Compare(string(ab), string(bb))
	})
	record, _ := stdjson.Marshal(struct {
		App        string
		Generation uint64
		Binds      []ParentBind
	}{app, generation, ordered})
	return fmt.Sprintf("%x", sha256.Sum256(record))
}

func parentBindApproved(digest string) (bool, error) {
	raw, err := appdata.ReadProtectedRecord(filepath.Join(parentBindApprovals, digest))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return string(raw) == digest+"\n", nil
}

func recordParentBindApproval(digest string) error {
	if err := os.Mkdir(parentBindApprovals, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if already, err := parentBindApproved(digest); err != nil || already {
		return err
	}
	f, err := os.CreateTemp(parentBindApprovals, ".approval-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(digest + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Link(f.Name(), filepath.Join(parentBindApprovals, digest)); err != nil {
		return err
	}
	if err := os.Remove(f.Name()); err != nil {
		return err
	}
	parent, err := os.Open(parentBindApprovals)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func appDataLease(ctx context.Context) (*appdata.ReadyLease, error) {
	return appdata.CheckReady(ctx)
}

// validateManagedVolumePath checks the actual bind source. A logical app
// subdirectory retains the existing template convention. Whole-parent and
// physical-alias binds require a separately reviewed configuration.
func validateManagedVolumePath(lease *appdata.ReadyLease, source string) error {
	if appdata.ReadSystemPolicy().State == appdata.Legacy {
		return nil
	}
	if !filepath.IsAbs(source) || strings.Contains(source, "$") {
		return errors.New("unresolved bind source on managed AppData host")
	}
	r, err := appdata.ClassifyManagedPath(source)
	if err != nil {
		return err
	}
	if r == appdata.Unrelated {
		return nil
	}
	logical, _ := appdata.AppData.LogicalPath()
	if r == appdata.Descendant && strings.HasPrefix(filepath.Clean(source), logical+"/") {
		return lease.VerifyLogicalBindSource(source)
	}
	return fmt.Errorf("bind source %q overlaps managed AppData; use an explicit logical app subdirectory", source)
}

func (a *ComposeApp) validateManagedBinds() error {
	return a.ReviewManagedBinds(context.Background(), "", false)
}

// ReviewManagedSettings resolves the proposed definition using the same
// project directory and environment as apply. The actual worker rechecks
// approval before starting any container.
func (a *ComposeApp) ReviewManagedSettings(ctx context.Context, yaml []byte, env *[]byte, confirmation string, persist bool) error {
	if appdata.ReadSystemPolicy().State == appdata.Legacy {
		return nil
	}
	if composeYAMLNamesAnotherApp(yaml, a.Name) {
		return ErrComposeAppNotMatch
	}
	dotEnv, err := a.DotEnv()
	if env != nil {
		dotEnv, err = parseEnv(*env)
	}
	if err != nil {
		return err
	}
	candidate, err := newComposeAppFromYAML(yaml, true, true, nil, a.WorkingDir, nil, dotEnv, nil)
	if err != nil {
		return err
	}
	return candidate.ReviewManagedBinds(ctx, confirmation, persist)
}

func (a *ComposeApp) ReviewManagedEnv(ctx context.Context, env []byte, confirmation string, persist bool) error {
	if appdata.ReadSystemPolicy().State == appdata.Legacy {
		return nil
	}
	if len(a.ComposeFiles) == 0 {
		return ErrComposeFileNotFound
	}
	yaml, err := os.ReadFile(a.ComposeFiles[0])
	if err != nil {
		return err
	}
	return a.ReviewManagedSettings(ctx, yaml, &env, confirmation, persist)
}

// ReviewManagedBinds is called with an owner-supplied confirmation at the
// authenticated API boundary. Workers and recovery callers pass no token and
// must find a persisted approval. Validation never writes unless persist is
// true and the exact warning digest is confirmed.
func (a *ComposeApp) ReviewManagedBinds(ctx context.Context, confirmation string, persist bool) error {
	lease, err := appDataLease(ctx)
	if err != nil {
		return err
	}
	defer lease.Close()
	if lease.Policy.Generation == 0 {
		return nil
	}
	var parentBinds []ParentBind
	for name, s := range a.Services {
		for _, v := range s.Volumes {
			if v.Type == types.VolumeTypeBind {
				if v.Source == "/DATA" {
					bind := ParentBind{Service: name, Target: v.Target, ReadOnly: v.ReadOnly, Propagation: "rprivate", Recursive: "enabled"}
					if v.Bind != nil {
						if v.Bind.SELinux != "" {
							return errors.New("relabeling the entire DATA hierarchy is unsafe")
						}
						if v.Bind.Propagation != "" {
							bind.Propagation = v.Bind.Propagation
						}
						if v.Bind.Recursive != "" {
							bind.Recursive = v.Bind.Recursive
						}
					}
					if (bind.Propagation != "rprivate" && bind.Propagation != "private") ||
						(bind.Recursive != "enabled" && !(bind.ReadOnly && bind.Recursive == "readonly")) {
						return errors.New("unsupported propagation or recursive access for the DATA parent bind")
					}
					bind.PotentialWrite = !bind.ReadOnly || bind.Recursive != "readonly"
					parentBinds = append(parentBinds, bind)
					continue
				}
				if err := validateManagedVolumePath(lease, v.Source); err != nil {
					return err
				}
			}
		}
	}
	for _, v := range a.Volumes {
		if device := v.DriverOpts["device"]; device != "" {
			if err := validateManagedVolumePath(lease, device); err != nil {
				return err
			}
		}
	}
	if len(parentBinds) != 0 {
		digest := parentBindDigest(a.Name, lease.Policy.Generation, parentBinds)
		approved, err := parentBindApproved(digest)
		if err != nil {
			return err
		}
		if approved {
			return nil
		}
		if confirmation != digest {
			return &ParentBindWarning{Digest: digest, Binds: parentBinds}
		}
		if persist {
			return recordParentBindApproval(digest)
		}
	}
	return nil
}
