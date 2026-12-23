package transfer

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/importer"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/storage"
)

const (
	ExportFormat        = "zond-export"
	MaxImportBundleSize = 32 * 1024 * 1024
)

// ConflictStrategy controls how ImportBundle handles a collection ID collision.
type ConflictStrategy string

const (
	ConflictAsk     ConflictStrategy = "ask"
	ConflictReplace ConflictStrategy = "replace"
	ConflictCopy    ConflictStrategy = "copy"
)

// BuildExportBundle constructs a whitelist-only portable ExportBundle (§6, §7).
// Secret values, login results, response caches, local file bindings, TLS files,
// insecure TLS flags, proxy settings, and trusted recipients are strictly excluded.
func BuildExportBundle(col domain.Collection, envs []domain.Environment) (domain.ExportBundle, error) {
	cleanCol := sanitizeCollectionForExport(col)
	if cleanCol.DescriptorSetB64 != "" {
		strippedB64, err := reStripDescriptorSet(cleanCol.DescriptorSetB64)
		if err != nil {
			return domain.ExportBundle{}, fmt.Errorf("strip descriptors for export: %w", err)
		}
		cleanCol.DescriptorSetB64 = strippedB64
	}

	cleanEnvs := make([]domain.Environment, 0, len(envs))
	for _, e := range envs {
		cleanEnvs = append(cleanEnvs, sanitizeEnvForExport(e, col.ID, col.ID))
	}

	return domain.ExportBundle{
		SchemaVersion: domain.SchemaVersion,
		Format:        ExportFormat,
		ExportedAt:    time.Now().UTC(),
		Collection:    cleanCol,
		Environments:  cleanEnvs,
	}, nil
}

// MarshalExportJSON renders the portable ExportBundle as pretty JSON for preview or saving.
func MarshalExportJSON(bundle domain.ExportBundle) ([]byte, error) {
	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal export bundle: %w", err)
	}
	return append(data, '\n'), nil
}

// ParseExportBundle validates size, format, and schema version without modifying workspace state.
func ParseExportBundle(data []byte) (domain.ExportBundle, error) {
	if len(data) == 0 {
		return domain.ExportBundle{}, errors.New("import file is empty")
	}
	if len(data) > MaxImportBundleSize {
		return domain.ExportBundle{}, fmt.Errorf("import file exceeds %d bytes limit", MaxImportBundleSize)
	}
	var bundle domain.ExportBundle
	if err := json.Unmarshal(data, &bundle); err != nil {
		return domain.ExportBundle{}, fmt.Errorf("parse export JSON: %w", err)
	}
	if bundle.Format != ExportFormat {
		return domain.ExportBundle{}, fmt.Errorf("unsupported export format %q (expected %q)", bundle.Format, ExportFormat)
	}
	if bundle.SchemaVersion <= 0 || bundle.SchemaVersion > domain.SchemaVersion {
		return domain.ExportBundle{}, fmt.Errorf("unsupported export schemaVersion %d", bundle.SchemaVersion)
	}
	if bundle.Collection.Name == "" && bundle.Collection.ID == "" {
		return domain.ExportBundle{}, errors.New("export bundle contains no collection")
	}
	return bundle, nil
}

// ImportBundle imports a validated ExportBundle into ws without making any network calls (§6, §7).
func ImportBundle(
	ws *storage.Workspace,
	secretStore secrets.Store,
	bundle domain.ExportBundle,
	strategy ConflictStrategy,
) (domain.ImportReport, error) {
	if ws.ReadOnly() {
		return domain.ImportReport{}, storage.ErrReadOnly
	}

	origColID := bundle.Collection.ID
	col := sanitizeCollectionForExport(bundle.Collection)
	if col.ID == "" || storage.ValidateID(col.ID) != nil {
		col.ID = storage.NewID("col")
	}
	col.Revision = 0

	report := domain.ImportReport{
		CollectionID:   col.ID,
		CollectionName: col.Name,
	}

	// Check for collection ID collision.
	_, loadErr := ws.LoadCollection(col.ID)
	exists := loadErr == nil
	if exists {
		switch strategy {
		case ConflictAsk, "":
			report.ConflictExists = true
			return report, nil
		case ConflictReplace:
			bakPath, err := ws.BackupCollection(col.ID)
			if err != nil {
				return domain.ImportReport{}, fmt.Errorf("backup existing collection: %w", err)
			}
			report.BackupPath = bakPath
		case ConflictCopy:
			col.ID = storage.NewID("col")
			if col.Name != "" {
				col.Name += " (copy)"
			}
			report.CollectionID = col.ID
			report.CollectionName = col.Name
		default:
			return domain.ImportReport{}, fmt.Errorf("unknown conflict strategy %q", strategy)
		}
	}

	if _, err := ws.SaveCollection(col, -1); err != nil {
		return domain.ImportReport{}, fmt.Errorf("save imported collection: %w", err)
	}

	wsID := ws.Meta().ID

	// Import environments safely: never overwrite secret status on existing secret names,
	// never import insecure TLS, never add trusted recipients.
	for _, rawEnv := range bundle.Environments {
		cleanEnv := sanitizeEnvForExport(rawEnv, origColID, col.ID)
		if storage.ValidateID(cleanEnv.Name) != nil {
			continue
		}
		if existingEnv, err := ws.LoadEnvironment(cleanEnv.Name); err == nil {
			cleanEnv = mergeImportedEnvPreservingSecrets(existingEnv, cleanEnv)
		}
		if err := ws.SaveEnvironment(cleanEnv); err != nil {
			return domain.ImportReport{}, fmt.Errorf("save imported environment %q: %w", cleanEnv.Name, err)
		}
		report.EnvsImported = append(report.EnvsImported, cleanEnv.Name)
		report.MissingSecrets = append(report.MissingSecrets, collectMissingSecrets(wsID, cleanEnv, secretStore)...)
	}

	// List file-based sources that can be rebound locally after import.
	for _, s := range col.Sources {
		if s.Kind == domain.SourceKindProto || (s.Kind == domain.SourceKindOpenAPI && s.URL == "") {
			report.SourcesToRebind = append(report.SourcesToRebind, domain.SourceRebind{
				SourceID: s.ID,
				Name:     s.Name,
				Kind:     s.Kind,
			})
		}
	}

	return report, nil
}

func sanitizeCollectionForExport(in domain.Collection) domain.Collection {
	out := domain.Collection{
		SchemaVersion:    domain.SchemaVersion,
		ID:               in.ID,
		Name:             in.Name,
		Variables:        whitelistVars(in.Variables),
		Operations:       slices.Clone(in.Operations),
		DescriptorSetB64: in.DescriptorSetB64,
	}

	if len(in.Sources) > 0 {
		out.Sources = make([]domain.Source, 0, len(in.Sources))
	}
	for _, s := range in.Sources {
		cleanSrc := domain.Source{
			ID:            s.ID,
			Kind:          s.Kind,
			Name:          s.Name,
			URL:           s.URL,
			Target:        s.Target,
			AuthProfileID: s.AuthProfileID,
			ContentHash:   s.ContentHash,
			SchemaOrigin:  s.SchemaOrigin,
		}
		// Keep only relative non-binding file references; drop absolute paths & local bindings.
		for _, f := range s.Files {
			if !strings.HasPrefix(f, "bind:") && !strings.HasPrefix(f, "/") {
				cleanSrc.Files = append(cleanSrc.Files, f)
			} else {
				cleanSrc.HasExternalRef = true
			}
		}
		for _, r := range s.ImportRoots {
			if !strings.HasPrefix(r, "bind:") && !strings.HasPrefix(r, "/") {
				cleanSrc.ImportRoots = append(cleanSrc.ImportRoots, r)
			} else {
				cleanSrc.HasExternalRef = true
			}
		}
		out.Sources = append(out.Sources, cleanSrc)
	}

	if len(in.Variants) > 0 {
		out.Variants = make([]domain.Variant, 0, len(in.Variants))
		for _, v := range in.Variants {
			out.Variants = append(out.Variants, sanitizeVariantForExport(v))
		}
	}
	if len(in.ManualRequests) > 0 {
		out.ManualRequests = make([]domain.ManualRequest, 0, len(in.ManualRequests))
		for _, mr := range in.ManualRequests {
			out.ManualRequests = append(out.ManualRequests, sanitizeManualRequestForExport(mr))
		}
	}
	if len(in.Archive) > 0 {
		out.Archive = make([]domain.ArchivedOp, 0, len(in.Archive))
		for _, arch := range in.Archive {
			cleanArch := domain.ArchivedOp{
				Operation:  arch.Operation,
				ArchivedAt: arch.ArchivedAt,
				Variants:   make([]domain.Variant, 0, len(arch.Variants)),
			}
			for _, v := range arch.Variants {
				cleanArch.Variants = append(cleanArch.Variants, sanitizeVariantForExport(v))
			}
			out.Archive = append(out.Archive, cleanArch)
		}
	}
	return out
}

func sanitizeVariantForExport(v domain.Variant) domain.Variant {
	v.Variables = whitelistVars(v.Variables)
	v.PathValues = maps.Clone(v.PathValues)
	v.QueryParams = slices.Clone(v.QueryParams)
	v.Headers = slices.Clone(v.Headers)
	v.Metadata = slices.Clone(v.Metadata)
	v.FormFields = slices.Clone(v.FormFields)
	v.ReviewReasons = slices.Clone(v.ReviewReasons)
	v.BinaryBindingID = ""
	if len(v.MultipartFields) > 0 {
		cleanMF := make([]domain.MultipartField, len(v.MultipartFields))
		for i, mf := range v.MultipartFields {
			mf.FileBindingID = ""
			cleanMF[i] = mf
		}
		v.MultipartFields = cleanMF
	}
	return v
}

func sanitizeManualRequestForExport(mr domain.ManualRequest) domain.ManualRequest {
	mr.Variables = whitelistVars(mr.Variables)
	mr.QueryParams = slices.Clone(mr.QueryParams)
	mr.Headers = slices.Clone(mr.Headers)
	mr.FormFields = slices.Clone(mr.FormFields)
	mr.BinaryBindingID = ""
	if len(mr.MultipartFields) > 0 {
		cleanMF := make([]domain.MultipartField, len(mr.MultipartFields))
		for i, mf := range mr.MultipartFields {
			mf.FileBindingID = ""
			cleanMF[i] = mf
		}
		mr.MultipartFields = cleanMF
	}
	return mr
}

func sanitizeEnvForExport(env domain.Environment, srcColID, dstColID string) domain.Environment {
	out := domain.Environment{
		SchemaVersion:        domain.SchemaVersion,
		Name:                 env.Name,
		Variables:            whitelistVars(env.Variables),
		DefaultAuthProfileID: env.DefaultAuthProfileID,
		AuthProfiles:         slices.Clone(env.AuthProfiles),
		TLSProfile:           sanitizeTLSForExport(env.TLSProfile),
	}
	if srcColID != "" && dstColID != "" && len(env.CollectionVars) > 0 {
		if vars := whitelistVars(env.CollectionVars[srcColID]); len(vars) > 0 {
			out.CollectionVars = map[string][]domain.Variable{dstColID: vars}
		}
	}
	if srcColID != "" && dstColID != "" && len(env.CollectionAuth) > 0 {
		if authID := strings.TrimSpace(env.CollectionAuth[srcColID]); authID != "" {
			out.CollectionAuth = map[string]string{dstColID: authID}
		}
	}
	// Never export insecure TLS overrides or local TLS file bindings (§6, §7).
	return out
}

func sanitizeTLSForExport(tls domain.TLSProfileRef) domain.TLSProfileRef {
	mode := tls.Mode
	if mode == "" || mode == domain.TLSModeInsecure || mode == domain.TLSModeCustomCA || mode == domain.TLSModeMTLS {
		// Always reset insecure and local-file-dependent modes to verified system TLS on export/import (§7).
		mode = domain.TLSModeSystem
	}
	return domain.TLSProfileRef{
		Mode: mode,
	}
}

func whitelistVars(in []domain.Variable) []domain.Variable {
	if len(in) == 0 {
		return nil
	}
	out := make([]domain.Variable, len(in))
	for i, v := range in {
		if v.Secret {
			v.Value = ""
		}
		out[i] = v
	}
	return out
}

func mergeImportedEnvPreservingSecrets(existing, imported domain.Environment) domain.Environment {
	secretNames := make(map[string]struct{}, len(existing.Variables))
	for _, v := range existing.Variables {
		if v.Secret {
			secretNames[v.Name] = struct{}{}
		}
	}
	for _, vars := range existing.CollectionVars {
		for _, v := range vars {
			if v.Secret {
				secretNames[v.Name] = struct{}{}
			}
		}
	}
	imported.Variables = slices.Clone(imported.Variables)
	for i := range imported.Variables {
		if _, isSecret := secretNames[imported.Variables[i].Name]; isSecret {
			// Secret names cannot be downgraded or overridden by plain imported values (§5).
			imported.Variables[i].Secret = true
			imported.Variables[i].Value = ""
		}
	}
	if len(existing.CollectionVars) > 0 || len(imported.CollectionVars) > 0 {
		mergedColVars := make(map[string][]domain.Variable, len(existing.CollectionVars)+len(imported.CollectionVars))
		for colID, vars := range existing.CollectionVars {
			mergedColVars[colID] = slices.Clone(vars)
		}
		for colID, vars := range imported.CollectionVars {
			cloned := slices.Clone(vars)
			for i := range cloned {
				if _, isSecret := secretNames[cloned[i].Name]; isSecret {
					cloned[i].Secret = true
					cloned[i].Value = ""
				}
			}
			mergedColVars[colID] = cloned
		}
		imported.CollectionVars = mergedColVars
	}
	if len(existing.CollectionAuth) > 0 || len(imported.CollectionAuth) > 0 {
		mergedColAuth := make(map[string]string, len(existing.CollectionAuth)+len(imported.CollectionAuth))
		maps.Copy(mergedColAuth, existing.CollectionAuth)
		maps.Copy(mergedColAuth, imported.CollectionAuth)
		imported.CollectionAuth = mergedColAuth
	}
	return imported
}

func collectMissingSecrets(wsID string, env domain.Environment, secretStore secrets.Store) []domain.MissingSecret {
	seen := make(map[string]struct{})
	var missing []domain.MissingSecret
	check := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		if secretStore == nil {
			missing = append(missing, domain.MissingSecret{Environment: env.Name, Name: name})
			return
		}
		if _, err := secretStore.Get(wsID, env.Name, name); err != nil {
			missing = append(missing, domain.MissingSecret{Environment: env.Name, Name: name})
		}
	}
	for _, v := range env.Variables {
		if v.Secret {
			check(v.Name)
		}
	}
	for _, vars := range env.CollectionVars {
		for _, v := range vars {
			if v.Secret {
				check(v.Name)
			}
		}
	}
	for _, p := range env.AuthProfiles {
		if p.BearerSecret != "" {
			check(p.BearerSecret)
		}
	}
	return missing
}

func reStripDescriptorSet(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &fds); err != nil {
		return "", err
	}
	stripped := importer.StripDescriptorSet(&fds)
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(stripped)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(out), nil
}
