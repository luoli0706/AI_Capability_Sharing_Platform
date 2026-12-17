package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"ascp-backend/internal/model"
	"ascp-backend/internal/pkg/esamedia"
	"ascp-backend/internal/pkg/kbcodec"
	"ascp-backend/internal/pkg/netguard"

	"gorm.io/gorm"
)

type mockFileKBRepo struct {
	mu          sync.RWMutex
	nextID      uint64
	docs        map[uint64]*model.KBDocument
	chunks      map[uint64][]model.KBChunk
	docCount    int
	totalChunks int
}

func (m *mockFileKBRepo) recalculateCounts(kbAssetID uint64) {
	docCount := 0
	totalChunks := 0
	for _, d := range m.docs {
		if d.KBAssetID == kbAssetID && !d.DeletedAt.Valid && !d.IsFolder {
			docCount++
		}
	}
	for _, list := range m.chunks {
		for _, c := range list {
			if c.KBAssetID == kbAssetID && !c.DeletedAt.Valid {
				totalChunks++
			}
		}
	}
	m.docCount = docCount
	m.totalChunks = totalChunks
}

func newMockFileKBRepo() *mockFileKBRepo {
	return &mockFileKBRepo{
		nextID: 1,
		docs:   make(map[uint64]*model.KBDocument),
		chunks: make(map[uint64][]model.KBChunk),
	}
}

func (m *mockFileKBRepo) CreateDocument(doc *model.KBDocument) error {
	doc.ID = m.nextID
	m.nextID++
	cp := *doc
	m.docs[doc.ID] = &cp
	return nil
}
func (m *mockFileKBRepo) EnsureFolderHierarchy(kbAssetID, uploaderID uint64, folderPath string) (*model.KBDocument, error) {
	return &model.KBDocument{ID: 99, KBAssetID: kbAssetID, FolderPath: folderPath, IsFolder: true}, nil
}
func (m *mockFileKBRepo) ListDocuments(kbAssetID uint64) ([]model.KBDocument, error) {
	var out []model.KBDocument
	for _, d := range m.docs {
		if d.KBAssetID == kbAssetID && !d.DeletedAt.Valid {
			out = append(out, *d)
		}
	}
	return out, nil
}
func (m *mockFileKBRepo) ListDocumentsByParent(kbAssetID uint64, parentFolder string) ([]model.KBDocument, error) {
	var out []model.KBDocument
	for _, d := range m.docs {
		if d.KBAssetID != kbAssetID {
			continue
		}
		if d.IsFolder {
			if parentFolder == "" {
				if d.FolderPath != "" && !strings.Contains(d.FolderPath, "/") {
					out = append(out, *d)
				}
			} else {
				prefix := parentFolder + "/"
				if strings.HasPrefix(d.FolderPath, prefix) && !strings.Contains(strings.TrimPrefix(d.FolderPath, prefix), "/") {
					out = append(out, *d)
				}
			}
		} else if d.FolderPath == parentFolder {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsFolder != out[j].IsFolder {
			return out[i].IsFolder
		}
		return out[i].FileName < out[j].FileName
	})
	return out, nil
}
func (m *mockFileKBRepo) filterParentAndExt(kbAssetID uint64, parentFolder, extGroup string) ([]model.KBDocument, error) {
	all, err := m.ListDocumentsByParent(kbAssetID, parentFolder)
	if err != nil {
		return nil, err
	}
	extGroup = strings.ToLower(strings.TrimSpace(extGroup))
	if extGroup == "" {
		return all, nil
	}
	filtered := make([]model.KBDocument, 0, len(all))
	for _, d := range all {
		if d.IsFolder {
			continue
		}
		ext := strings.ToLower(d.FileExt)
		if extGroup == "image" {
			switch ext {
			case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".bmp", ".ico", ".avif":
				filtered = append(filtered, d)
			}
		} else if extGroup == "txt" && ext == ".txt" {
			filtered = append(filtered, d)
		}
	}
	return filtered, nil
}
func (m *mockFileKBRepo) ListDocumentsByParentPaged(kbAssetID uint64, parentFolder string, offset, limit int, extGroup string) ([]model.KBDocument, int64, error) {
	all, err := m.filterParentAndExt(kbAssetID, parentFolder, extGroup)
	if err != nil {
		return nil, 0, err
	}
	total := int64(len(all))
	if offset < 0 {
		offset = 0
	}
	if offset >= len(all) {
		return []model.KBDocument{}, total, nil
	}
	end := len(all)
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	return all[offset:end], total, nil
}
func (m *mockFileKBRepo) GetFolderSummary(kbAssetID uint64, parentFolder string, extGroup string) (int64, time.Time, error) {
	all, err := m.filterParentAndExt(kbAssetID, parentFolder, extGroup)
	if err != nil {
		return 0, time.Time{}, err
	}
	var maxT time.Time
	for _, d := range all {
		if d.UpdatedAt.After(maxT) {
			maxT = d.UpdatedAt
		}
	}
	return int64(len(all)), maxT, nil
}
func (m *mockFileKBRepo) FindDocumentByID(kbAssetID, docID uint64) (*model.KBDocument, error) {
	if d, ok := m.docs[docID]; ok && d.KBAssetID == kbAssetID && !d.DeletedAt.Valid {
		return d, nil
	}
	return nil, gorm.ErrRecordNotFound
}
func (m *mockFileKBRepo) FindDeletedDocumentByID(kbAssetID, docID uint64) (*model.KBDocument, error) {
	if d, ok := m.docs[docID]; ok && d.KBAssetID == kbAssetID && d.DeletedAt.Valid {
		cp := *d
		return &cp, nil
	}
	return nil, gorm.ErrRecordNotFound
}
func (m *mockFileKBRepo) ListMatchingFiles(kbAssetID uint64, scope string, docID uint64, folderPath string) ([]model.KBDocument, error) {
	var out []model.KBDocument
	for _, d := range m.docs {
		if d.KBAssetID != kbAssetID || d.IsFolder {
			continue
		}
		switch scope {
		case "file":
			if d.ID == docID {
				out = append(out, *d)
			}
		case "folder":
			if folderPath == "" || d.FolderPath == folderPath || strings.HasPrefix(d.FolderPath, folderPath+"/") {
				out = append(out, *d)
			}
		case "all":
			out = append(out, *d)
		}
	}
	return out, nil
}
func (m *mockFileKBRepo) ListSubtreeDocuments(kbAssetID uint64, folderPath string) ([]model.KBDocument, error) {
	var out []model.KBDocument
	prefix := folderPath + "/"
	for _, d := range m.docs {
		if d.KBAssetID != kbAssetID || d.DeletedAt.Valid {
			continue
		}
		if d.IsFolder {
			if strings.HasPrefix(d.FolderPath, prefix) {
				out = append(out, *d)
			}
		} else if d.FolderPath == folderPath || strings.HasPrefix(d.FolderPath, prefix) {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsFolder != out[j].IsFolder {
			return out[i].IsFolder
		}
		if out[i].FolderPath != out[j].FolderPath {
			return out[i].FolderPath < out[j].FolderPath
		}
		return out[i].FileName < out[j].FileName
	})
	return out, nil
}
func (m *mockFileKBRepo) FileExistsInFolder(kbAssetID uint64, folderPath, fileName string, excludeDocID uint64) (bool, error) {
	for _, d := range m.docs {
		if d.KBAssetID == kbAssetID && !d.DeletedAt.Valid && !d.IsFolder && d.FolderPath == folderPath && d.FileName == fileName && d.ID != excludeDocID {
			return true, nil
		}
	}
	return false, nil
}
func (m *mockFileKBRepo) FolderExists(kbAssetID uint64, folderPath string, excludeDocID uint64) (bool, error) {
	for _, d := range m.docs {
		if d.KBAssetID == kbAssetID && !d.DeletedAt.Valid && d.IsFolder && d.FolderPath == folderPath && d.ID != excludeDocID {
			return true, nil
		}
	}
	return false, nil
}
func (m *mockFileKBRepo) RenameFile(kbAssetID, docID uint64, newName, newExt string) error {
	if d, ok := m.docs[docID]; ok && d.KBAssetID == kbAssetID && !d.IsFolder {
		d.FileName = newName
		d.FileExt = newExt
		return nil
	}
	return gorm.ErrRecordNotFound
}
func (m *mockFileKBRepo) RenameFolder(kbAssetID, folderDocID uint64, oldPath, newName, newPath string) error {
	folder, ok := m.docs[folderDocID]
	if !ok || folder.KBAssetID != kbAssetID || !folder.IsFolder {
		return gorm.ErrRecordNotFound
	}
	folder.FileName = newName
	folder.FolderPath = newPath
	oldPrefix := oldPath + "/"
	newPrefix := newPath + "/"
	for _, d := range m.docs {
		if d.KBAssetID != kbAssetID || d.ID == folderDocID {
			continue
		}
		if d.FolderPath == oldPath {
			d.FolderPath = newPath
		} else if strings.HasPrefix(d.FolderPath, oldPrefix) {
			d.FolderPath = newPrefix + strings.TrimPrefix(d.FolderPath, oldPrefix)
		}
	}
	return nil
}
func (m *mockFileKBRepo) MoveDocument(kbAssetID, docID uint64, targetFolder string) error {
	if d, ok := m.docs[docID]; ok && d.KBAssetID == kbAssetID {
		d.FolderPath = targetFolder
		return nil
	}
	return gorm.ErrRecordNotFound
}
func (m *mockFileKBRepo) ReplaceDocumentChunks(kbAssetID uint64, doc *model.KBDocument, chunks []model.KBChunk) error {
	cp := *doc
	m.docs[doc.ID] = &cp
	if m.chunks == nil {
		m.chunks = make(map[uint64][]model.KBChunk)
	}
	m.chunks[doc.ID] = chunks
	m.recalculateCounts(kbAssetID)
	return nil
}
func (m *mockFileKBRepo) CompleteDocumentParsing(kbAssetID, docID uint64, chunks []model.KBChunk) error {
	if m.chunks == nil {
		m.chunks = make(map[uint64][]model.KBChunk)
	}
	m.chunks[docID] = chunks
	m.recalculateCounts(kbAssetID)
	return nil
}
func (m *mockFileKBRepo) FailDocumentParsing(docID uint64, errMsg string) error { return nil }
func (m *mockFileKBRepo) RecalculateKBCounts(kbAssetID uint64) error {
	m.recalculateCounts(kbAssetID)
	return nil
}
func (m *mockFileKBRepo) ListChunks(kbAssetID, docID uint64, page, pageSize int) ([]model.KBChunk, int64, error) {
	return nil, 0, nil
}
func (m *mockFileKBRepo) DeleteDocument(kbAssetID, docID uint64) error {
	now := time.Now()
	if d, ok := m.docs[docID]; ok && d.KBAssetID == kbAssetID && !d.DeletedAt.Valid {
		d.DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
	}
	for i := range m.chunks[docID] {
		if m.chunks[docID][i].KBAssetID == kbAssetID && !m.chunks[docID][i].DeletedAt.Valid {
			m.chunks[docID][i].DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
		}
	}
	m.recalculateCounts(kbAssetID)
	return nil
}
func (m *mockFileKBRepo) DeleteFolderRecursive(kbAssetID uint64, folderPath string) ([]string, error) {
	now := time.Now()
	var paths []string
	for _, d := range m.docs {
		if d.KBAssetID != kbAssetID || d.DeletedAt.Valid {
			continue
		}
		if d.FolderPath == folderPath || strings.HasPrefix(d.FolderPath, folderPath+"/") {
			d.DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
			for i := range m.chunks[d.ID] {
				if m.chunks[d.ID][i].KBAssetID == kbAssetID && !m.chunks[d.ID][i].DeletedAt.Valid {
					m.chunks[d.ID][i].DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
				}
			}
			if !d.IsFolder && d.FilePath != "" {
				paths = append(paths, d.FilePath)
			}
		}
	}
	m.recalculateCounts(kbAssetID)
	return paths, nil
}
func (m *mockFileKBRepo) RestoreDocument(kbAssetID, docID uint64) error {
	if d, ok := m.docs[docID]; ok && d.KBAssetID == kbAssetID && d.DeletedAt.Valid {
		d.DeletedAt = gorm.DeletedAt{}
		for i := range m.chunks[docID] {
			if m.chunks[docID][i].KBAssetID == kbAssetID && m.chunks[docID][i].DeletedAt.Valid {
				m.chunks[docID][i].DeletedAt = gorm.DeletedAt{}
			}
		}
		m.recalculateCounts(kbAssetID)
		return nil
	}
	return gorm.ErrRecordNotFound
}
func (m *mockFileKBRepo) RestoreFolderRecursive(kbAssetID, folderDocID uint64, folderPath string, deletedAt time.Time) error {
	folder, ok := m.docs[folderDocID]
	if !ok || folder.KBAssetID != kbAssetID || !folder.DeletedAt.Valid {
		return gorm.ErrRecordNotFound
	}
	folder.DeletedAt = gorm.DeletedAt{}
	winStart := deletedAt.Add(-2 * time.Second)
	winEnd := deletedAt.Add(2 * time.Second)
	for _, d := range m.docs {
		if d.KBAssetID != kbAssetID || d.ID == folderDocID || !d.DeletedAt.Valid {
			continue
		}
		if (d.FolderPath == folderPath || strings.HasPrefix(d.FolderPath, folderPath+"/")) &&
			!d.DeletedAt.Time.Before(winStart) && !d.DeletedAt.Time.After(winEnd) {
			d.DeletedAt = gorm.DeletedAt{}
			for i := range m.chunks[d.ID] {
				if m.chunks[d.ID][i].KBAssetID == kbAssetID && m.chunks[d.ID][i].DeletedAt.Valid {
					m.chunks[d.ID][i].DeletedAt = gorm.DeletedAt{}
				}
			}
		}
	}
	m.recalculateCounts(kbAssetID)
	return nil
}
func (m *mockFileKBRepo) SearchChunks(kbAssetID uint64, query string, topK int) ([]model.KBSearchHit, error) {
	qLower := strings.ToLower(strings.TrimSpace(query))
	var hits []model.KBSearchHit
	for docID, list := range m.chunks {
		fileName := ""
		if d, ok := m.docs[docID]; ok && !d.DeletedAt.Valid {
			fileName = d.FileName
		}
		for _, c := range list {
			if c.KBAssetID != kbAssetID || c.DeletedAt.Valid {
				continue
			}
			if qLower == "" || strings.Contains(strings.ToLower(c.Content), qLower) {
				hits = append(hits, model.KBSearchHit{
					ChunkID:    c.ID,
					DocID:      c.DocID,
					FileName:   fileName,
					ChunkIndex: c.ChunkIndex,
					Content:    c.Content,
					Score:      1,
				})
			}
		}
	}
	return hits, nil
}

func (m *mockFileKBRepo) FindDocumentByFilePath(filePath string) (*model.KBDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, d := range m.docs {
		if !d.DeletedAt.Valid && !d.IsFolder && d.FilePath == filePath {
			cp := *d
			return &cp, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

func (m *mockFileKBRepo) UpdateStorageSyncState(docID uint64, tier, ossKey string, syncedAt, lastAccessedAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.docs[docID]
	if !ok || d.DeletedAt.Valid {
		return gorm.ErrRecordNotFound
	}
	d.StorageTier = tier
	d.OSSKey = ossKey
	if syncedAt != nil {
		t := *syncedAt
		d.OSSSyncedAt = &t
	}
	if lastAccessedAt != nil {
		t := *lastAccessedAt
		d.LastAccessedAt = &t
	}
	return nil
}

func (m *mockFileKBRepo) UpdateObfMediaKey(docID uint64, obfMediaKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.docs[docID]
	if !ok || d.DeletedAt.Valid {
		return gorm.ErrRecordNotFound
	}
	d.ObfMediaKey = obfMediaKey
	return nil
}

func (m *mockFileKBRepo) TouchLastAccessed(docID uint64, accessedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.docs[docID]
	if !ok || d.DeletedAt.Valid {
		return gorm.ErrRecordNotFound
	}
	t := accessedAt
	d.LastAccessedAt = &t
	return nil
}

func (m *mockFileKBRepo) ListUnsyncedLocalDocs(limit int) ([]model.KBDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.KBDocument
	for _, d := range m.docs {
		if !d.DeletedAt.Valid && !d.IsFolder && d.FilePath != "" &&
			(d.StorageTier == model.StorageTierLocal || d.StorageTier == "") {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *mockFileKBRepo) ListImageDocsMissingObfMedia(limit int) ([]model.KBDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.KBDocument
	for _, d := range m.docs {
		if !d.DeletedAt.Valid && !d.IsFolder && d.FilePath != "" &&
			d.ObfMediaKey == "" && esamedia.IsAcceleratableImageExt(d.FileExt) {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *mockFileKBRepo) ListEvictableSyncedDocs(cutoff time.Time, limit int) ([]model.KBDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.KBDocument
	for _, d := range m.docs {
		if d.DeletedAt.Valid || d.IsFolder || d.FilePath == "" || d.StorageTier != model.StorageTierSynced {
			continue
		}
		acc := d.UpdatedAt
		if d.LastAccessedAt != nil {
			acc = *d.LastAccessedAt
		}
		if acc.Before(cutoff) {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := out[i].UpdatedAt, out[j].UpdatedAt
		if out[i].LastAccessedAt != nil {
			ti = *out[i].LastAccessedAt
		}
		if out[j].LastAccessedAt != nil {
			tj = *out[j].LastAccessedAt
		}
		if ti.Equal(tj) {
			return out[i].ID < out[j].ID
		}
		return ti.Before(tj)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *mockFileKBRepo) ListLRUSyncedDocs(limit int) ([]model.KBDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.KBDocument
	for _, d := range m.docs {
		if !d.DeletedAt.Valid && !d.IsFolder && d.FilePath != "" && d.StorageTier == model.StorageTierSynced {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := out[i].UpdatedAt, out[j].UpdatedAt
		if out[i].LastAccessedAt != nil {
			ti = *out[i].LastAccessedAt
		}
		if out[j].LastAccessedAt != nil {
			tj = *out[j].LastAccessedAt
		}
		if ti.Equal(tj) {
			return out[i].ID < out[j].ID
		}
		return ti.Before(tj)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *mockFileKBRepo) TryMarkOSSOnly(docID uint64, cutoff *time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.docs[docID]
	if !ok || d.DeletedAt.Valid || d.StorageTier != model.StorageTierSynced {
		return false, nil
	}
	if cutoff != nil {
		acc := d.UpdatedAt
		if d.LastAccessedAt != nil {
			acc = *d.LastAccessedAt
		}
		if !acc.Before(*cutoff) {
			return false, nil
		}
	}
	d.StorageTier = model.StorageTierOSSOnly
	return true, nil
}

func TestNormalizeFolderPath(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"/guides/api/", "guides/api", false},
		{`\guides\\nested\`, "guides/nested", false},
		{"guides/../secret", "", true},
		{"./guides", "", true},
	}

	for _, tc := range cases {
		got, err := NormalizeFolderPath(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("NormalizeFolderPath(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("NormalizeFolderPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestKBDownloadPreviewAndZip(t *testing.T) {
	tmpDir := t.TempDir()
	f1 := filepath.Join(tmpDir, "intro.md")
	f2 := filepath.Join(tmpDir, "auth.md")
	f3 := filepath.Join(tmpDir, "readme.md")
	_ = os.WriteFile(f1, []byte("# Intro\nHello"), 0644)           // 13 bytes
	_ = os.WriteFile(f2, []byte("# Auth\nJWT token"), 0644)        // 16 bytes
	_ = os.WriteFile(f3, []byte("# Root Readme"), 0644)            // 13 bytes

	kbRepo := newMockFileKBRepo()
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "guides", FileName: "intro.md", FileSize: 13, FilePath: f1})
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "guides/api", FileName: "auth.md", FileSize: 16, FilePath: f2})
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "", FileName: "readme.md", FileSize: 13, FilePath: f3})

	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-docs", AssetType: model.AssetTypeKB, DomainID: 1, OwnerID: 10, Visibility: model.VisibilityPublic, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{members: map[uint64]map[uint64]string{}}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")

	// 1. Recursive folder preview ("guides" includes "guides/intro.md" + "guides/api/auth.md")
	prevFolder, err := kbSvc.GetDownloadPreview(10, false, 1, "folder", 0, "/guides/", 0)
	if err != nil {
		t.Fatalf("GetDownloadPreview folder failed: %v", err)
	}
	if prevFolder.FileCount != 2 || prevFolder.TotalBytes != 29 {
		t.Fatalf("expected 2 files / 29 bytes, got %+v", prevFolder)
	}

	// 2. All files preview
	prevAll, err := kbSvc.GetDownloadPreview(10, false, 1, "all", 0, "", 0)
	if err != nil {
		t.Fatalf("GetDownloadPreview all failed: %v", err)
	}
	if prevAll.FileCount != 3 || prevAll.TotalBytes != 42 {
		t.Fatalf("expected 3 files / 42 bytes, got %+v", prevAll)
	}

	// 3. Single file preview
	prevFile, err := kbSvc.GetDownloadPreview(10, false, 1, "file", 2, "", 0)
	if err != nil {
		t.Fatalf("GetDownloadPreview file failed: %v", err)
	}
	if prevFile.FileCount != 1 || prevFile.TotalBytes != 16 || prevFile.Target != "guides/api/auth.md" {
		t.Fatalf("unexpected single file preview: %+v", prevFile)
	}

	// 4. Download folder as zip and inspect entries
	fn, ct, zipBytes, err := kbSvc.DownloadKB(10, false, 1, "folder", 0, "guides", 0)
	if err != nil {
		t.Fatalf("DownloadKB folder failed: %v", err)
	}
	if fn != "kb-docs.zip" || ct != "application/zip" {
		t.Fatalf("unexpected filename/contentType: %s %s", fn, ct)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("invalid zip output: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("expected 2 files in zip, got %d", len(zr.File))
	}
}

type mockAuditRepo struct {
	logs []model.AssetAuditLog
}

func (m *mockAuditRepo) Create(ctx context.Context, log *model.AssetAuditLog) error {
	cp := *log
	cp.ID = uint64(len(m.logs) + 1)
	m.logs = append(m.logs, cp)
	return nil
}

func (m *mockAuditRepo) ListManagedLogs(ctx context.Context, userID uint64, managedDomainIDs, managedOrgIDs []uint64, q model.AuditLogQuery) ([]model.AssetAuditLog, int64, error) {
	domSet := toUint64Set(managedDomainIDs)
	orgSet := toUint64Set(managedOrgIDs)
	var out []model.AssetAuditLog
	for _, l := range m.logs {
		if l.OperatorID == userID || domSet[l.DomainID] || (l.AssetType == "org" && orgSet[l.AssetID]) {
			out = append(out, l)
		}
	}
	return out, int64(len(out)), nil
}

func TestKBMoveCopyAndAuditLogs(t *testing.T) {
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "intro.md")
	_ = os.WriteFile(srcFile, []byte("# Intro\nHello world"), 0644)

	kbRepo := newMockFileKBRepo()
	_ = kbRepo.CreateDocument(&model.KBDocument{
		KBAssetID: 1, FolderPath: "guides", FileName: "intro.md", FileExt: ".md", FileSize: 19, FilePath: srcFile,
	})
	_ = kbRepo.CreateDocument(&model.KBDocument{
		KBAssetID: 1, FolderPath: "archive", FileName: "intro.md", FileExt: ".md", FileSize: 19, FilePath: srcFile,
	})

	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-docs", Name: "Docs KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleMember, 30: model.DomainRoleAdmin},
		},
	}
	auditRepo := &mockAuditRepo{}

	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")
	kbSvc.SetAuditRepos(auditRepo, nil)
	auditSvc := NewAuditService(auditRepo, domainRepo, nil)

	// 1. Move to folder with conflict -> error
	if _, err := kbSvc.MoveDocument(10, false, 1, 1, "archive"); err == nil {
		t.Fatal("expected conflict error when moving to folder with same filename")
	}

	// 2. Move to root ("") -> succeeds and logs kb.file_move
	moved, err := kbSvc.MoveDocument(10, false, 1, 1, "")
	if err != nil {
		t.Fatalf("MoveDocument to root failed: %v", err)
	}
	if moved.FolderPath != "" {
		t.Fatalf("expected root folder_path '', got %q", moved.FolderPath)
	}

	// 3. Copy to "archive" -> auto-deduplicates to "intro-copy.md" and logs kb.file_copy
	copied, err := kbSvc.CopyDocument(10, false, 1, 1, "archive", "")
	if err != nil {
		t.Fatalf("CopyDocument failed: %v", err)
	}
	if copied.FileName != "intro-copy.md" || copied.FolderPath != "archive" {
		t.Fatalf("expected archive/intro-copy.md, got %s/%s", copied.FolderPath, copied.FileName)
	}
	if _, err := os.Stat(copied.FilePath); err != nil {
		t.Fatalf("expected copied file on disk, got err: %v", err)
	}

	// 4. Verify audit logs & scoping
	if len(auditRepo.logs) != 2 || auditRepo.logs[0].Action != model.AuditActionKBFileMove || auditRepo.logs[1].Action != model.AuditActionKBFileCopy {
		t.Fatalf("unexpected audit logs: %+v", auditRepo.logs)
	}
	adminLogs, total, err := auditSvc.ListManagedLogs(context.Background(), 30, model.AuditLogQuery{})
	if err != nil || total != 2 || len(adminLogs) != 2 {
		t.Fatalf("expected domain admin (30) to see 2 logs, got total=%d len=%d err=%v", total, len(adminLogs), err)
	}
	strangerLogs, totalStranger, err := auditSvc.ListManagedLogs(context.Background(), 99, model.AuditLogQuery{})
	if err != nil || totalStranger != 0 || len(strangerLogs) != 0 {
		t.Fatalf("expected stranger (99) to see 0 logs, got total=%d", totalStranger)
	}
}

func TestKBCreateAndUpdateMarkdownFile(t *testing.T) {
	tmpDir := t.TempDir()
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-md", Name: "Markdown KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}
	auditRepo := &mockAuditRepo{}

	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")
	kbSvc.SetAuditRepos(auditRepo, nil)

	// 1. CreateMarkdownFile without extension -> auto-appends .md
	doc1, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FolderPath: "/guides/",
		FileName:   "quickstart",
		Content:    "# Quickstart\nStep 1",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile failed: %v", err)
	}
	if doc1.FileName != "quickstart.md" || doc1.FolderPath != "guides" || doc1.ChunkCount != 1 {
		t.Fatalf("unexpected created doc: %+v", doc1)
	}

	// 1b. CreateMarkdownFile with .video extension -> accepted
	videoDoc, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FolderPath: "guides",
		FileName:   "demo.video",
		Content:    "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile .video failed: %v", err)
	}
	if videoDoc.FileName != "demo.video" || videoDoc.FileExt != ".video" {
		t.Fatalf("unexpected .video doc: %+v", videoDoc)
	}

	// 2. Duplicate CreateMarkdownFile -> 409 Conflict
	_, err = kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FolderPath: "guides",
		FileName:   "quickstart.md",
		Content:    "dup",
	})
	var appErr *AppError
	if !errors.As(err, &appErr) || appErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on duplicate file, got %v", err)
	}

	// Create a second file to test rename conflict
	_, err = kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FolderPath: "guides",
		FileName:   "existing.md",
		Content:    "existing",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile second failed: %v", err)
	}

	// 3. Rename conflict on UpdateMarkdownContent -> 409 Conflict
	_, err = kbSvc.UpdateMarkdownContent(10, false, 1, doc1.ID, model.UpdateKBFileRequest{
		FileName: "existing.md",
		Content:  "updated",
	})
	if !errors.As(err, &appErr) || appErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on rename collision, got %v", err)
	}

	// 4. Valid UpdateMarkdownContent with rename + new multi-line content
	longContent := strings.Repeat("ASCP knowledge base markdown content. ", 30)
	updated, err := kbSvc.UpdateMarkdownContent(10, false, 1, doc1.ID, model.UpdateKBFileRequest{
		FileName: "getting-started",
		Content:  longContent,
	})
	if err != nil {
		t.Fatalf("UpdateMarkdownContent failed: %v", err)
	}
	if updated.FileName != "getting-started.md" || updated.ChunkCount < 2 {
		t.Fatalf("expected renamed file with >=2 re-indexed chunks, got %+v", updated)
	}
	diskBytes, err := os.ReadFile(updated.FilePath)
	if err != nil {
		t.Fatalf("os.ReadFile failed: %v", err)
	}
	if !kbcodec.IsEncryptedAtRest(diskBytes) {
		t.Fatalf("expected updated disk file to be encrypted with %s", kbcodec.MagicHeader)
	}
	decrypted, err := kbcodec.DecryptAtRest(diskBytes, "test-storage-secret")
	if err != nil || string(decrypted) != longContent {
		t.Fatalf("expected decrypted updated content to match, err=%v", err)
	}

	// 5. Verify audit logs include kb.file_create and kb.file_update
	if len(auditRepo.logs) != 4 ||
		auditRepo.logs[0].Action != model.AuditActionKBFileCreate ||
		auditRepo.logs[3].Action != model.AuditActionKBFileUpdate {
		t.Fatalf("unexpected audit logs: %+v", auditRepo.logs)
	}
}

func makeTestFileHeader(t *testing.T, fieldName, filename string, content []byte) *multipart.FileHeader {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		t.Fatalf("CreateFormFile failed: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("Write part failed: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart writer failed: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("ParseMultipartForm failed: %v", err)
	}
	return req.MultipartForm.File[fieldName][0]
}

func TestKBAnyFileUploadSizeLimitAndRawPreview(t *testing.T) {
	tmpDir := t.TempDir()
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-media", Name: "Media KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10, Visibility: model.VisibilityPublic, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")

	// 1. Upload PNG image (no chunks created)
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}
	pngFH := makeTestFileHeader(t, "file", "diagram.png", pngBytes)
	docs, err := kbSvc.UploadDocuments(10, false, 1, "assets", "", []*multipart.FileHeader{pngFH})
	if err != nil {
		t.Fatalf("UploadDocuments .png failed: %v", err)
	}
	if len(docs) != 1 || docs[0].ChunkCount != 0 || docs[0].ParseStatus != model.ParseStatusCompleted {
		t.Fatalf("expected 1 completed binary doc with chunk_count=0, got %+v", docs)
	}

	// 2. GetDocumentContent returns is_binary=true and empty content
	contentRes, err := kbSvc.GetDocumentContent(10, false, 1, docs[0].ID, false, 0)
	if err != nil {
		t.Fatalf("GetDocumentContent failed: %v", err)
	}
	if isBin, _ := contentRes["is_binary"].(bool); !isBin || contentRes["content"] != "" {
		t.Fatalf("expected is_binary=true & empty content, got %+v", contentRes)
	}

	// 3. GetDocumentRaw returns exact PNG bytes & image/png
	fn, mt, isSVG, raw, err := kbSvc.GetDocumentRaw(10, false, 1, docs[0].ID, false, 0)
	if err != nil {
		t.Fatalf("GetDocumentRaw failed: %v", err)
	}
	if fn != "diagram.png" || mt != "image/png" || isSVG || !bytes.Equal(raw, pngBytes) {
		t.Fatalf("unexpected raw result: fn=%s mt=%s isSVG=%v len=%d", fn, mt, isSVG, len(raw))
	}

	// 4. Reject > 10MB file with 400 Bad Request
	oversized := make([]byte, maxKBFileSize+1)
	bigFH := makeTestFileHeader(t, "file", "huge.bin", oversized)
	_, err = kbSvc.UploadDocuments(10, false, 1, "", "", []*multipart.FileHeader{bigFH})
	var appErr *AppError
	if !errors.As(err, &appErr) || appErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for >10MB file, got %v", err)
	}

	// 5. Upload a .md file and verify DownloadPreview & DownloadKB include both .md and .png
	mdBytes := []byte("# Notes\nSee diagram")
	mdFH := makeTestFileHeader(t, "file", "notes.md", mdBytes)
	if _, err := kbSvc.UploadDocuments(10, false, 1, "", "", []*multipart.FileHeader{mdFH}); err != nil {
		t.Fatalf("UploadDocuments .md failed: %v", err)
	}

	prev, err := kbSvc.GetDownloadPreview(10, false, 1, "all", 0, "", 0)
	if err != nil {
		t.Fatalf("GetDownloadPreview failed: %v", err)
	}
	wantTotal := int64(len(pngBytes) + len(mdBytes))
	if prev.FileCount != 2 || prev.TotalBytes != wantTotal {
		t.Fatalf("expected 2 files / %d bytes, got %+v", wantTotal, prev)
	}

	zipName, zipCT, zipData, err := kbSvc.DownloadKB(10, false, 1, "all", 0, "", 0)
	if err != nil || zipName != "kb-media.zip" || zipCT != "application/zip" {
		t.Fatalf("DownloadKB failed: name=%s ct=%s err=%v", zipName, zipCT, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("expected 2 files in zip, err=%v", err)
	}
}

func TestKBAtRestEncryptionAndTransportObfuscation(t *testing.T) {
	tmpDir := t.TempDir()
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-enc", Name: "Encrypted KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10, Visibility: model.VisibilityPublic, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{members: map[uint64]map[uint64]string{}}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")

	plainText := "# Secret Architecture\nSensitive plaintext that must NEVER appear on disk."
	doc, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FileName: "arch.md",
		Content:  plainText,
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile failed: %v", err)
	}

	// 1. Disk file starts with ASCPENC1 and does NOT contain plaintext
	diskBytes, err := os.ReadFile(doc.FilePath)
	if err != nil {
		t.Fatalf("os.ReadFile failed: %v", err)
	}
	if !kbcodec.IsEncryptedAtRest(diskBytes) {
		t.Fatalf("expected disk file to start with %s", kbcodec.MagicHeader)
	}
	if bytes.Contains(diskBytes, []byte("Sensitive plaintext")) {
		t.Fatal("disk file must not contain plaintext")
	}

	// 2. GetDocumentContent (obf=false) returns exact plaintext
	plainRes, err := kbSvc.GetDocumentContent(10, false, 1, doc.ID, false, 0)
	if err != nil {
		t.Fatalf("GetDocumentContent(obf=false) failed: %v", err)
	}
	if plainRes["content"] != plainText {
		t.Fatalf("unexpected content: %v", plainRes["content"])
	}

	// 3. GetDocumentContent (obf=true) returns obfuscated=true, payload, and empty content
	obfRes, err := kbSvc.GetDocumentContent(10, false, 1, doc.ID, true, 0)
	if err != nil {
		t.Fatalf("GetDocumentContent(obf=true) failed: %v", err)
	}
	if obfRes["obfuscated"] != true || obfRes["content"] != "" {
		t.Fatalf("unexpected obfuscated response metadata: %+v", obfRes)
	}
	payloadB64, _ := obfRes["payload"].(string)
	obfBytes, err := base64.StdEncoding.DecodeString(payloadB64)
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	deobfBytes, err := kbcodec.DeobfuscateTransport(obfBytes)
	if err != nil {
		t.Fatalf("DeobfuscateTransport failed: %v", err)
	}
	if string(deobfBytes) != plainText {
		t.Fatalf("deobfuscated content mismatch: got %q want %q", string(deobfBytes), plainText)
	}

	// 4. GetDocumentRaw (obf=false & obf=true)
	_, mtPlain, _, rawPlain, err := kbSvc.GetDocumentRaw(10, false, 1, doc.ID, false, 0)
	if err != nil || !strings.HasPrefix(mtPlain, "text/markdown") || string(rawPlain) != plainText {
		t.Fatalf("GetDocumentRaw(obf=false) mismatch: mt=%s err=%v", mtPlain, err)
	}
	_, mtObf, _, rawObf, err := kbSvc.GetDocumentRaw(10, false, 1, doc.ID, true, 0)
	if err != nil || mtObf != "application/octet-stream" {
		t.Fatalf("GetDocumentRaw(obf=true) mismatch: mt=%s err=%v", mtObf, err)
	}
	rawDeobf, err := kbcodec.DeobfuscateTransport(rawObf)
	if err != nil || string(rawDeobf) != plainText {
		t.Fatalf("GetDocumentRaw deobfuscation mismatch: err=%v", err)
	}

	// 5. DownloadKB returns exact plaintext (single file)
	_, _, dlPlain, err := kbSvc.DownloadKB(10, false, 1, "file", doc.ID, "", 0)
	if err != nil || string(dlPlain) != plainText {
		t.Fatalf("DownloadKB file mismatch: err=%v", err)
	}

	// 6. EncryptExistingPlainFiles encrypts legacy plain KB files and skips non-KB dirs
	legacyPath := filepath.Join(tmpDir, "1", "legacy.md")
	if err := os.WriteFile(legacyPath, []byte("legacy plain text"), 0644); err != nil {
		t.Fatalf("write legacy file failed: %v", err)
	}
	skillDir := filepath.Join(tmpDir, "skills", "99")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("mkdir skill dir failed: %v", err)
	}
	skillPkgPath := filepath.Join(skillDir, "pkg.zip")
	if err := os.WriteFile(skillPkgPath, []byte("PK-skill-zip"), 0644); err != nil {
		t.Fatalf("write skill file failed: %v", err)
	}

	count, err := kbSvc.EncryptExistingPlainFiles(context.Background())
	if err != nil {
		t.Fatalf("EncryptExistingPlainFiles failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 legacy file encrypted, got %d", count)
	}

	legacyDisk, _ := os.ReadFile(legacyPath)
	if !kbcodec.IsEncryptedAtRest(legacyDisk) {
		t.Fatal("expected legacy KB file to be encrypted at rest")
	}
	legacyPlain, err := kbcodec.DecryptAtRest(legacyDisk, "test-storage-secret")
	if err != nil || string(legacyPlain) != "legacy plain text" {
		t.Fatalf("decrypted legacy mismatch: err=%v", err)
	}

	skillDisk, _ := os.ReadFile(skillPkgPath)
	if string(skillDisk) != "PK-skill-zip" {
		t.Fatal("expected non-KB skills file to remain untouched")
	}
}

func TestListDocumentsLazy(t *testing.T) {
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-lazy", Name: "Lazy KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10, Visibility: model.VisibilityDomain, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {
				10: model.DomainRoleOwner,
				20: model.DomainRoleMember,
			},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, t.TempDir(), "test-storage-secret")

	// Seed hierarchy:
	// - guides (folder)
	//   - intro.md (file)
	//   - guides/api (folder)
	//     - auth.md (file)
	// - notes (folder)
	// - readme.md (root file)
	seed := []model.KBDocument{
		{KBAssetID: 1, FolderPath: "guides", IsFolder: true, FileName: "guides", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "guides/api", IsFolder: true, FileName: "api", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "notes", IsFolder: true, FileName: "notes", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "", IsFolder: false, FileName: "readme.md", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "guides", IsFolder: false, FileName: "intro.md", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "guides/api", IsFolder: false, FileName: "auth.md", UploaderID: 10},
	}
	for i := range seed {
		if err := kbRepo.CreateDocument(&seed[i]); err != nil {
			t.Fatalf("seed CreateDocument failed: %v", err)
		}
	}

	// 1. Root "" as domain member (userID 20): returns top-level folders ("guides", "notes") + root file ("readme.md"), NOT nested grandchild files
	rootDocs, err := kbSvc.ListDocumentsLazy(20, false, 1, "", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazy root failed: %v", err)
	}
	if len(rootDocs) != 3 {
		t.Fatalf("expected 3 root items, got %d: %+v", len(rootDocs), rootDocs)
	}
	if !rootDocs[0].IsFolder || rootDocs[0].FolderPath != "guides" ||
		!rootDocs[1].IsFolder || rootDocs[1].FolderPath != "notes" ||
		rootDocs[2].IsFolder || rootDocs[2].FileName != "readme.md" {
		t.Fatalf("unexpected root lazy items: %+v", rootDocs)
	}

	// 2. Subfolder "guides" (and unnormalized "/guides/"): returns "guides/api" folder + "guides/intro.md", NOT "guides/api/auth.md"
	guideDocs, err := kbSvc.ListDocumentsLazy(20, false, 1, "/guides/", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazy guides failed: %v", err)
	}
	if len(guideDocs) != 2 {
		t.Fatalf("expected 2 items under guides, got %d: %+v", len(guideDocs), guideDocs)
	}
	if !guideDocs[0].IsFolder || guideDocs[0].FolderPath != "guides/api" ||
		guideDocs[1].IsFolder || guideDocs[1].FileName != "intro.md" {
		t.Fatalf("unexpected guides lazy items: %+v", guideDocs)
	}

	// 3. Invalid traversal path is rejected
	if _, err := kbSvc.ListDocumentsLazy(20, false, 1, "../secret", 0); err == nil {
		t.Fatal("expected error for invalid folder_path traversal")
	}

	// 4. Non-member cannot access domain-visibility KB
	if _, err := kbSvc.ListDocumentsLazy(99, false, 1, "", 0); err == nil {
		t.Fatal("expected forbidden error for non-member on domain KB")
	}
}

func TestRenameDocument_FileAndFolder(t *testing.T) {
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-rename", Name: "Rename KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10, Visibility: model.VisibilityDomain, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {
				10: model.DomainRoleOwner,
				20: model.DomainRoleMember,
			},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, t.TempDir(), "test-storage-secret")

	// Seed folders and files
	_ = kbRepo.CreateDocument(&model.KBDocument{ID: 1, KBAssetID: 1, IsFolder: true, FolderPath: "guides", FileName: "guides"})
	_ = kbRepo.CreateDocument(&model.KBDocument{ID: 2, KBAssetID: 1, IsFolder: true, FolderPath: "guides/api", FileName: "api"})
	_ = kbRepo.CreateDocument(&model.KBDocument{ID: 3, KBAssetID: 1, IsFolder: false, FolderPath: "guides", FileName: "intro.md", FileExt: ".md", FilePath: "/tmp/orig-1.md"})
	_ = kbRepo.CreateDocument(&model.KBDocument{ID: 4, KBAssetID: 1, IsFolder: false, FolderPath: "guides", FileName: "other.txt", FileExt: ".txt", FilePath: "/tmp/orig-2.txt"})
	_ = kbRepo.CreateDocument(&model.KBDocument{ID: 5, KBAssetID: 1, IsFolder: false, FolderPath: "guides/api", FileName: "auth.md", FileExt: ".md", FilePath: "/tmp/orig-3.md"})
	_ = kbRepo.CreateDocument(&model.KBDocument{ID: 6, KBAssetID: 1, IsFolder: true, FolderPath: "notes", FileName: "notes"})

	// 1. Non-admin member cannot rename (403)
	if _, err := kbSvc.RenameDocument(20, false, 1, 3, "renamed.md"); err == nil {
		t.Fatal("expected forbidden error for plain member")
	} else {
		assertAppErrStatus(t, err, http.StatusForbidden)
	}

	// 2. Invalid name with '/' -> 400
	if _, err := kbSvc.RenameDocument(10, false, 1, 3, "bad/name.md"); err == nil {
		t.Fatal("expected bad request for slash in name")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
	}

	// 3. Duplicate file name in same folder -> 409
	if _, err := kbSvc.RenameDocument(10, false, 1, 3, "other.txt"); err == nil {
		t.Fatal("expected conflict for duplicate file name")
	} else {
		assertAppErrStatus(t, err, http.StatusConflict)
	}

	// 4. Successful file rename updates file_name and file_ext while keeping file_path unchanged
	renamedFile, err := kbSvc.RenameDocument(10, false, 1, 3, "  getting-started.txt  ")
	if err != nil {
		t.Fatalf("RenameDocument file failed: %v", err)
	}
	if renamedFile.FileName != "getting-started.txt" || renamedFile.FileExt != ".txt" {
		t.Fatalf("unexpected renamed file metadata: %+v", renamedFile)
	}
	if renamedFile.FilePath != "/tmp/orig-1.md" {
		t.Fatalf("expected physical FilePath unchanged, got %s", renamedFile.FilePath)
	}

	// 5. Duplicate folder name -> 409
	if _, err := kbSvc.RenameDocument(10, false, 1, 1, "notes"); err == nil {
		t.Fatal("expected conflict for duplicate folder name")
	} else {
		assertAppErrStatus(t, err, http.StatusConflict)
	}

	// 6. Successful folder rename cascades folder_path prefix to nested subfolders and files
	renamedFolder, err := kbSvc.RenameDocument(10, false, 1, 1, "docs")
	if err != nil {
		t.Fatalf("RenameDocument folder failed: %v", err)
	}
	if renamedFolder.FileName != "docs" || renamedFolder.FolderPath != "docs" {
		t.Fatalf("unexpected renamed folder: %+v", renamedFolder)
	}
	if kbRepo.docs[2].FolderPath != "docs/api" || kbRepo.docs[2].FileName != "api" {
		t.Fatalf("expected nested subfolder updated to docs/api, got %+v", kbRepo.docs[2])
	}
	if kbRepo.docs[3].FolderPath != "docs" {
		t.Fatalf("expected direct child file folder_path=docs, got %s", kbRepo.docs[3].FolderPath)
	}
	if kbRepo.docs[5].FolderPath != "docs/api" {
		t.Fatalf("expected nested child file folder_path=docs/api, got %s", kbRepo.docs[5].FolderPath)
	}
	if kbRepo.docs[6].FolderPath != "notes" {
		t.Fatalf("expected sibling folder notes untouched, got %s", kbRepo.docs[6].FolderPath)
	}
}

func TestKBService_ListDocumentsLazyPagedAndMeta(t *testing.T) {
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {
				ID:         1,
				AssetCode:  "kb-paged",
				Name:       "Paged KB",
				AssetType:  model.AssetTypeKB,
				DomainID:   100,
				OwnerID:    10,
				Visibility: model.VisibilityDomain,
				Status:     model.AssetStatusPublished,
			},
		},
	}
	domainRepo := &mockP1DomainRepo{
		domains: map[uint64]*model.BizDomain{
			100: {ID: 100, Visibility: "private"},
		},
		members: map[uint64]map[uint64]string{
			100: {10: model.DomainRoleOwner, 20: model.DomainRoleMember},
		},
	}
	userRepo := &mockP1UserRepo{
		users: map[uint64]*model.SysUser{
			10: {ID: 10, Username: "alice", Nickname: "Alice", Avatar: "data:image/png;base64,HUGE_AVATAR_A"},
			20: {ID: 20, Username: "bob", Nickname: "Bob", Avatar: "data:image/png;base64,HUGE_AVATAR_B"},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, t.TempDir(), "secret")
	kbSvc.SetAuditRepos(nil, userRepo)

	now := time.Now().UTC()
	_ = kbRepo.CreateDocument(&model.KBDocument{
		ID: 1, KBAssetID: 1, IsFolder: true, FolderPath: "assets", FileName: "assets",
		ParseStatus: model.ParseStatusCompleted, UploaderID: 10, UpdatedAt: now,
	})
	_ = kbRepo.CreateDocument(&model.KBDocument{
		ID: 2, KBAssetID: 1, IsFolder: false, FolderPath: "", FileName: "a-note.txt", FileExt: ".txt",
		FileSize: 128, FilePath: "/secret/path/a.txt", FileHash: "hash-a", ErrorMsg: "none", ChunkCount: 3,
		ParseStatus: model.ParseStatusCompleted, UploaderID: 10, UpdatedAt: now,
	})
	_ = kbRepo.CreateDocument(&model.KBDocument{
		ID: 3, KBAssetID: 1, IsFolder: false, FolderPath: "", FileName: "b-cover.png", FileExt: ".png",
		FileSize: 2048, FilePath: "/secret/path/b.png", FileHash: "hash-b",
		ParseStatus: model.ParseStatusCompleted, UploaderID: 20, UpdatedAt: now,
	})
	_ = kbRepo.CreateDocument(&model.KBDocument{
		ID: 4, KBAssetID: 1, IsFolder: false, FolderPath: "", FileName: "c-photo.JPG", FileExt: ".JPG",
		FileSize: 4096, FilePath: "/secret/path/c.jpg", FileHash: "hash-c",
		ParseStatus: model.ParseStatusCompleted, UploaderID: 10, UpdatedAt: now,
	})
	_ = kbRepo.CreateDocument(&model.KBDocument{
		ID: 5, KBAssetID: 1, IsFolder: false, FolderPath: "", FileName: "d-chapter.txt", FileExt: ".txt",
		FileSize: 512, FilePath: "/secret/path/d.txt", FileHash: "hash-d",
		ParseStatus: model.ParseStatusCompleted, UploaderID: 20, UpdatedAt: now,
	})

	// 1. Pagination: offset=0, limit=2 -> folder "assets" + "a-note.txt", total=5, has_more=true, next_offset=2
	page1, err := kbSvc.ListDocumentsLazyPaged(20, false, 1, "", 0, 2, "", "", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazyPaged page1 failed: %v", err)
	}
	if page1.Total != 5 || !page1.HasMore || page1.NextOffset != 2 {
		t.Fatalf("unexpected page1 metadata: total=%d hasMore=%v nextOffset=%d", page1.Total, page1.HasMore, page1.NextOffset)
	}
	items1, ok := page1.List.([]model.KBDocumentListItem)
	if !ok || len(items1) != 2 {
		t.Fatalf("expected 2 KBDocumentListItem items, got %T (%v)", page1.List, page1.List)
	}
	if !items1[0].IsFolder || items1[0].FileName != "assets" || items1[1].FileName != "a-note.txt" {
		t.Fatalf("unexpected page1 ordering: %+v", items1)
	}

	// Verify deduplicated Users map without Avatar and omitted heavy fields in JSON
	if len(page1.Users) != 1 || page1.Users[10].Username != "alice" || page1.Users[10].Nickname != "Alice" {
		t.Fatalf("unexpected deduplicated users on page1: %+v", page1.Users)
	}
	rawJSON, err := json.Marshal(page1)
	if err != nil {
		t.Fatalf("json.Marshal page1 failed: %v", err)
	}
	jsonStr := string(rawJSON)
	for _, forbidden := range []string{"HUGE_AVATAR", `"avatar"`, `"file_path"`, `"file_hash"`, `"error_msg"`, `"chunk_count"`, `"uploader"`} {
		if strings.Contains(jsonStr, forbidden) {
			t.Fatalf("expected slim JSON to omit %s, got: %s", forbidden, jsonStr)
		}
	}

	// Page 2: offset=2, limit=2 -> "b-cover.png", "c-photo.JPG" (both uploaders 10 & 20)
	page2, err := kbSvc.ListDocumentsLazyPaged(20, false, 1, "", 2, 2, "", "", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazyPaged page2 failed: %v", err)
	}
	if !page2.HasMore || page2.NextOffset != 4 || len(page2.Users) != 2 {
		t.Fatalf("unexpected page2 result: %+v", page2)
	}

	// Page 3: offset=4, limit=2 -> "d-chapter.txt", has_more=false, next_offset=5
	page3, err := kbSvc.ListDocumentsLazyPaged(20, false, 1, "", 4, 2, "", "", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazyPaged page3 failed: %v", err)
	}
	if page3.HasMore || page3.NextOffset != 5 {
		t.Fatalf("unexpected page3 metadata: hasMore=%v nextOffset=%d", page3.HasMore, page3.NextOffset)
	}

	// 2. ext_group=image + fields=minimal
	imgRes, err := kbSvc.ListDocumentsLazyPaged(20, false, 1, "", 0, 0, "image", "minimal", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazyPaged image+minimal failed: %v", err)
	}
	if imgRes.Total != 2 || imgRes.HasMore {
		t.Fatalf("unexpected image+minimal counts: total=%d hasMore=%v", imgRes.Total, imgRes.HasMore)
	}
	imgItems, ok := imgRes.List.([]model.KBDocumentMinimalItem)
	if !ok || len(imgItems) != 2 || imgItems[0].FileName != "b-cover.png" || imgItems[1].FileName != "c-photo.JPG" {
		t.Fatalf("unexpected image minimal items: %+v", imgRes.List)
	}
	if len(imgRes.Users) != 0 {
		t.Fatalf("expected empty users map for fields=minimal, got %+v", imgRes.Users)
	}

	// 3. ext_group=txt + fields=minimal
	txtRes, err := kbSvc.ListDocumentsLazyPaged(20, false, 1, "", 0, 0, "txt", "minimal", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazyPaged txt+minimal failed: %v", err)
	}
	txtItems, ok := txtRes.List.([]model.KBDocumentMinimalItem)
	if !ok || len(txtItems) != 2 || txtItems[0].FileName != "a-note.txt" || txtItems[1].FileName != "d-chapter.txt" {
		t.Fatalf("unexpected txt minimal items: %+v", txtRes.List)
	}

	// 4. ETag stability & change detection
	etag1, err := kbSvc.GetFolderETag(20, false, 1, "", 0, 2, "", "", 0)
	if err != nil || etag1 == "" {
		t.Fatalf("GetFolderETag failed: etag=%q err=%v", etag1, err)
	}
	etag2, err := kbSvc.GetFolderETag(20, false, 1, "", 0, 2, "", "", 0)
	if err != nil || etag1 != etag2 {
		t.Fatalf("expected stable ETag, got %q vs %q (err=%v)", etag1, etag2, err)
	}

	// 5. GetDocumentMeta single-node lookup + 403/404 checks
	meta, err := kbSvc.GetDocumentMeta(20, false, 1, 3, 0)
	if err != nil {
		t.Fatalf("GetDocumentMeta failed: %v", err)
	}
	if meta.ID != 3 || meta.FileName != "b-cover.png" || meta.FileSize != 2048 {
		t.Fatalf("unexpected GetDocumentMeta result: %+v", meta)
	}
	if _, err := kbSvc.GetDocumentMeta(999, false, 1, 3, 0); err == nil {
		t.Fatal("expected forbidden error for non-member")
	} else {
		assertAppErrStatus(t, err, http.StatusForbidden)
	}
	if _, err := kbSvc.GetDocumentMeta(20, false, 1, 9999, 0); err == nil {
		t.Fatal("expected not found error for missing doc")
	} else {
		assertAppErrStatus(t, err, http.StatusNotFound)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestKBBilibiliPreview(t *testing.T) {
	tmpDir := t.TempDir()
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-bili", Name: "Bili KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}

	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")
	svcImpl := kbSvc.(*kbService)

	// Create .bili file with BV ID in filename (doc1), .bili file with BV ID in content (doc2), and invalid file (doc3)
	doc1, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FileName: "BV1xx411c7mD.bili",
		Content:  "https://www.bilibili.com/video/BV1xx411c7mD",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile .bili failed: %v", err)
	}
	doc2, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FileName: "tutorial-video.bili",
		Content:  "watch: https://www.bilibili.com/video/BV1ab411c7XY?p=1",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile tutorial-video.bili failed: %v", err)
	}
	doc3, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FileName: "notes.md",
		Content:  "# Just markdown",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile notes.md failed: %v", err)
	}

	// 1. Valid 200 OK video
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Referer") != "https://www.bilibili.com" {
				t.Fatalf("expected Referer header, got %q", req.Header.Get("Referer"))
			}
			body := `<html><head><title>Go Concurrency_哔哩哔哩_bilibili</title><meta property="og:title" content="Go Concurrency Tutorial"><meta property="og:image" content="//i0.hdslb.com/bfs/archive/cover.jpg"></head><body>ok</body></html>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	prev1, err := kbSvc.GetBilibiliPreview(10, false, 1, doc1.ID, 0)
	if err != nil {
		t.Fatalf("GetBilibiliPreview doc1 failed: %v", err)
	}
	if !prev1.Available || prev1.StatusCode != 200 || prev1.BVID != "BV1xx411c7mD" || prev1.Title != "Go Concurrency Tutorial" || prev1.Cover != "https://i0.hdslb.com/bfs/archive/cover.jpg" || !strings.Contains(prev1.EmbedURL, "bvid=BV1xx411c7mD") {
		t.Fatalf("unexpected prev1: %+v", prev1)
	}

	// 2. Fallback to .bili content + deleted video marker on HTTP 200
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`<html><body>啊叻？视频不见了</body></html>`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	prev2, err := kbSvc.GetBilibiliPreview(10, false, 1, doc2.ID, 0)
	if err != nil {
		t.Fatalf("GetBilibiliPreview doc2 failed: %v", err)
	}
	if prev2.Available || prev2.StatusCode != http.StatusNotFound || prev2.BVID != "BV1ab411c7XY" {
		t.Fatalf("expected unavailable deleted video preview, got %+v", prev2)
	}

	// 3. HTTP 404 status
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	prev404, err := kbSvc.GetBilibiliPreview(10, false, 1, doc1.ID, 0)
	if err != nil || prev404.Available || prev404.StatusCode != 404 {
		t.Fatalf("expected 404 unavailable preview, got %+v err=%v", prev404, err)
	}

	// 4. Invalid filename without BV ID -> 400
	if _, err := kbSvc.GetBilibiliPreview(10, false, 1, doc3.ID, 0); err == nil {
		t.Fatal("expected 400 BadRequest for file without BV ID")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
	}

	// 5. Redirect to disallowed host is blocked
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Location", "https://evil.example.com/steal")
			return &http.Response{
				StatusCode: http.StatusFound,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     hdr,
			}, nil
		}),
	}
	prevRedirectBlocked, err := kbSvc.GetBilibiliPreview(10, false, 1, doc1.ID, 0)
	if err != nil {
		t.Fatalf("GetBilibiliPreview redirect blocked returned error: %v", err)
	}
	if prevRedirectBlocked.Available {
		t.Fatalf("expected disallowed redirect to fail preview, got %+v", prevRedirectBlocked)
	}

	// 6. Unsafe og:image scheme is rejected (Cover == "")
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `<html><head><meta property="og:title" content="Safe Title"><meta property="og:image" content="javascript:alert(1)"></head></html>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	prevUnsafeCover, err := kbSvc.GetBilibiliPreview(10, false, 1, doc1.ID, 0)
	if err != nil {
		t.Fatalf("GetBilibiliPreview unsafe cover failed: %v", err)
	}
	if !prevUnsafeCover.Available || prevUnsafeCover.Cover != "" {
		t.Fatalf("expected unsafe og:image to be stripped, got %+v", prevUnsafeCover)
	}
}

func TestKBMoveFolder(t *testing.T) {
	tmpDir := t.TempDir()
	kbRepo := newMockFileKBRepo()
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "src", IsFolder: true, FileName: "src"})                   // ID 1
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "src/sub", IsFolder: true, FileName: "sub"})               // ID 2
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "src/sub", IsFolder: false, FileName: "a.md"})             // ID 3
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "dest", IsFolder: true, FileName: "dest"})                 // ID 4
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "conflict-parent", IsFolder: true, FileName: "conflict-parent"}) // ID 5
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "conflict-parent/src", IsFolder: true, FileName: "src"})   // ID 6

	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-mv", Name: "Move KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")

	// 1. Prevent moving folder into itself or subfolder -> 400
	if _, err := kbSvc.MoveDocument(10, false, 1, 1, "src"); err == nil {
		t.Fatal("expected 400 when moving folder into itself")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
	}
	if _, err := kbSvc.MoveDocument(10, false, 1, 1, "src/sub"); err == nil {
		t.Fatal("expected 400 when moving folder into its subfolder")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
	}

	// 2. Conflict when target already has folder with same name -> 409
	if _, err := kbSvc.MoveDocument(10, false, 1, 1, "conflict-parent"); err == nil {
		t.Fatal("expected 409 when target folder already contains same-named folder")
	} else {
		assertAppErrStatus(t, err, http.StatusConflict)
	}

	// 3. Valid move into "dest" -> cascades to "dest/src", "dest/src/sub", and file "a.md"
	moved, err := kbSvc.MoveDocument(10, false, 1, 1, "dest")
	if err != nil {
		t.Fatalf("MoveDocument folder into dest failed: %v", err)
	}
	if moved.FolderPath != "dest/src" {
		t.Fatalf("expected folder_path 'dest/src', got %q", moved.FolderPath)
	}
	if kbRepo.docs[2].FolderPath != "dest/src/sub" || kbRepo.docs[3].FolderPath != "dest/src/sub" {
		t.Fatalf("expected cascaded descendant paths 'dest/src/sub', got sub=%q file=%q", kbRepo.docs[2].FolderPath, kbRepo.docs[3].FolderPath)
	}

	// 4. Valid move back to root ("") -> cascades back to "src"
	movedRoot, err := kbSvc.MoveDocument(10, false, 1, 1, "")
	if err != nil {
		t.Fatalf("MoveDocument folder to root failed: %v", err)
	}
	if movedRoot.FolderPath != "src" || kbRepo.docs[2].FolderPath != "src/sub" || kbRepo.docs[3].FolderPath != "src/sub" {
		t.Fatalf("expected root cascaded paths, got root=%q sub=%q file=%q", movedRoot.FolderPath, kbRepo.docs[2].FolderPath, kbRepo.docs[3].FolderPath)
	}
}

func TestKBDeleteAndRestoreDocument(t *testing.T) {
	tmpDir := t.TempDir()
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-del", Name: "Delete KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, tmpDir, "test-storage-secret")

	// 1. Single file delete preserves disk file and soft-deletes chunks; restore brings both back
	fileDoc, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FileName: "undo-me.md",
		Content:  "# Undo Test",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile failed: %v", err)
	}
	if kbRepo.totalChunks == 0 {
		t.Fatalf("expected chunks to be created for undo-me.md, got totalChunks=%d", kbRepo.totalChunks)
	}
	if err := kbSvc.DeleteDocument(10, false, 1, fileDoc.ID); err != nil {
		t.Fatalf("DeleteDocument file failed: %v", err)
	}
	if _, err := os.Stat(fileDoc.FilePath); err != nil {
		t.Fatalf("expected physical file preserved on disk after soft-delete, got %v", err)
	}
	if kbRepo.totalChunks != 0 {
		t.Fatalf("expected totalChunks=0 after soft-delete, got %d", kbRepo.totalChunks)
	}
	if hits, _ := kbRepo.SearchChunks(1, "Undo Test", 5); len(hits) != 0 {
		t.Fatalf("expected SearchChunks to return 0 hits after soft-delete, got %d", len(hits))
	}
	restoredFile, err := kbSvc.RestoreDocument(10, false, 1, fileDoc.ID)
	if err != nil {
		t.Fatalf("RestoreDocument file failed: %v", err)
	}
	if restoredFile.FileName != "undo-me.md" || restoredFile.DeletedAt.Valid {
		t.Fatalf("unexpected restored file: %+v", restoredFile)
	}
	if kbRepo.totalChunks == 0 {
		t.Fatalf("expected totalChunks restored after RestoreDocument, got %d", kbRepo.totalChunks)
	}
	if hits, _ := kbRepo.SearchChunks(1, "Undo Test", 5); len(hits) == 0 {
		t.Fatal("expected SearchChunks to find restored document chunks")
	}

	// 2. Restore file conflict -> 409 when active file with same name exists
	if err := kbSvc.DeleteDocument(10, false, 1, fileDoc.ID); err != nil {
		t.Fatalf("DeleteDocument file 2nd time failed: %v", err)
	}
	if _, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FileName: "undo-me.md",
		Content:  "# Replacement",
	}); err != nil {
		t.Fatalf("CreateMarkdownFile replacement failed: %v", err)
	}
	if _, err := kbSvc.RestoreDocument(10, false, 1, fileDoc.ID); err == nil {
		t.Fatal("expected 409 conflict restoring file when active duplicate exists")
	} else {
		assertAppErrStatus(t, err, http.StatusConflict)
	}

	// 3. Folder delete + restore: descendants & chunks deleted together are restored, earlier-deleted sibling NOT resurrected
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "proj", IsFolder: true, FileName: "proj"})
	projFolderID := kbRepo.nextID - 1
	keepFile, err := kbSvc.CreateMarkdownFile(10, false, 1, model.CreateKBFileRequest{
		FolderPath: "proj",
		FileName:   "keep.md",
		Content:    "# Keep Folder Chunk",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownFile keep.md failed: %v", err)
	}
	keepFileID := keepFile.ID
	_ = kbRepo.CreateDocument(&model.KBDocument{
		KBAssetID:  1,
		FolderPath: "proj",
		IsFolder:   false,
		FileName:   "old-deleted.md",
		DeletedAt:  gorm.DeletedAt{Time: time.Now().Add(-10 * time.Second), Valid: true},
	})
	oldDeletedID := kbRepo.nextID - 1

	chunksBeforeFolderDel := kbRepo.totalChunks
	if err := kbSvc.DeleteDocument(10, false, 1, projFolderID); err != nil {
		t.Fatalf("DeleteDocument folder failed: %v", err)
	}
	if hits, _ := kbRepo.SearchChunks(1, "Keep Folder Chunk", 5); len(hits) != 0 {
		t.Fatalf("expected SearchChunks not to find deleted folder doc, got %d", len(hits))
	}
	if _, err := kbSvc.RestoreDocument(10, false, 1, projFolderID); err != nil {
		t.Fatalf("RestoreDocument folder failed: %v", err)
	}
	if kbRepo.docs[projFolderID].DeletedAt.Valid || kbRepo.docs[keepFileID].DeletedAt.Valid {
		t.Fatal("expected folder and sibling file to be restored")
	}
	if !kbRepo.docs[oldDeletedID].DeletedAt.Valid {
		t.Fatal("expected earlier-deleted file NOT to be resurrected on folder restore")
	}
	if kbRepo.totalChunks != chunksBeforeFolderDel {
		t.Fatalf("expected totalChunks=%d after folder restore, got %d", chunksBeforeFolderDel, kbRepo.totalChunks)
	}
	if hits, _ := kbRepo.SearchChunks(1, "Keep Folder Chunk", 5); len(hits) == 0 {
		t.Fatal("expected SearchChunks to find restored folder doc chunks")
	}

	// 4. Folder restore conflict -> 409
	if err := kbSvc.DeleteDocument(10, false, 1, projFolderID); err != nil {
		t.Fatalf("DeleteDocument folder 2nd time failed: %v", err)
	}
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "proj", IsFolder: true, FileName: "proj"})
	if _, err := kbSvc.RestoreDocument(10, false, 1, projFolderID); err == nil {
		t.Fatal("expected 409 conflict restoring folder when active folder exists")
	} else {
		assertAppErrStatus(t, err, http.StatusConflict)
	}

	// 5. Folder name with '_' ('a_b' vs 'axb'): deleting 'a_b' must NOT delete 'axb'
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "a_b", IsFolder: true, FileName: "a_b"})
	abFolderID := kbRepo.nextID - 1
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "a_b/sub", IsFolder: false, FileName: "in-ab.md"})
	inABID := kbRepo.nextID - 1
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "axb", IsFolder: true, FileName: "axb"})
	axbFolderID := kbRepo.nextID - 1
	_ = kbRepo.CreateDocument(&model.KBDocument{KBAssetID: 1, FolderPath: "axb/sub", IsFolder: false, FileName: "in-axb.md"})
	inAXBID := kbRepo.nextID - 1

	if err := kbSvc.DeleteDocument(10, false, 1, abFolderID); err != nil {
		t.Fatalf("DeleteDocument a_b folder failed: %v", err)
	}
	if !kbRepo.docs[abFolderID].DeletedAt.Valid || !kbRepo.docs[inABID].DeletedAt.Valid {
		t.Fatal("expected a_b and its child to be soft-deleted")
	}
	if kbRepo.docs[axbFolderID].DeletedAt.Valid || kbRepo.docs[inAXBID].DeletedAt.Valid {
		t.Fatal("expected sibling folder axb and its child NOT to be deleted when deleting a_b")
	}
}

func TestResolveExternalVideoURL(t *testing.T) {
	kbSvc := NewKBService(nil, nil, nil, nil, nil, t.TempDir(), "test-secret")
	svcImpl := kbSvc.(*kbService)

	callCount := 0
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			callCount++
			if req.Header.Get("User-Agent") != externalVideoResolveUserAgent {
				t.Fatalf("unexpected User-Agent: %s", req.Header.Get("User-Agent"))
			}
			switch req.URL.String() {
			case "https://v.douyin.com/xyz/":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://www.douyin.com/video/7123456789012345678"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case "https://b23.tv/abc":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://b23.tv/def"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case "https://b23.tv/def":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://www.bilibili.com/video/BV1xx411c7mD"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case "https://b23.tv/direct":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			case "https://b23.tv/missing":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    req,
				}, nil
			default:
				t.Fatalf("unexpected outbound request to %s", req.URL.String())
				return nil, nil
			}
		}),
	}

	// SSRF guard & allowlist rejections (must not make any outbound calls)
	rejected := []string{
		"",
		"http://127.0.0.1:8080/secret",
		"http://localhost/admin",
		"https://example.com/video",
		"ftp://v.douyin.com/xyz",
		"https://v.douyin.com.evil.com/xyz",
	}
	for _, raw := range rejected {
		if _, err := kbSvc.ResolveExternalVideoURL(context.Background(), raw); err == nil {
			t.Fatalf("expected error for rejected URL %q", raw)
		} else {
			assertAppErrStatus(t, err, http.StatusBadRequest)
		}
	}
	if callCount != 0 {
		t.Fatalf("expected 0 outbound calls for rejected URLs, got %d", callCount)
	}

	// 1-hop Douyin short link resolution
	resolved, err := kbSvc.ResolveExternalVideoURL(context.Background(), "https://v.douyin.com/xyz/")
	if err != nil {
		t.Fatalf("ResolveExternalVideoURL douyin failed: %v", err)
	}
	if resolved != "https://www.douyin.com/video/7123456789012345678" {
		t.Fatalf("unexpected resolved douyin url: %s", resolved)
	}
	if callCount != 1 {
		t.Fatalf("expected 1 call for douyin 1-hop redirect, got %d", callCount)
	}

	// 2-hop Bilibili short link resolution
	callCount = 0
	resolved, err = kbSvc.ResolveExternalVideoURL(context.Background(), "https://b23.tv/abc")
	if err != nil {
		t.Fatalf("ResolveExternalVideoURL b23.tv 2-hop failed: %v", err)
	}
	if resolved != "https://www.bilibili.com/video/BV1xx411c7mD" {
		t.Fatalf("unexpected resolved b23 url: %s", resolved)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 calls for b23.tv 2-hop redirect, got %d", callCount)
	}

	// 200 OK without Location returns final URL
	resolved, err = kbSvc.ResolveExternalVideoURL(context.Background(), "https://b23.tv/direct")
	if err != nil {
		t.Fatalf("ResolveExternalVideoURL 200 failed: %v", err)
	}
	if resolved != "https://b23.tv/direct" {
		t.Fatalf("expected https://b23.tv/direct, got %s", resolved)
	}

	// >= 400 returns error
	if _, err := kbSvc.ResolveExternalVideoURL(context.Background(), "https://b23.tv/missing"); err == nil {
		t.Fatal("expected error for 404 short link")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
	}

	// Exceeding 2 allowlisted redirect hops without leaving allowlist returns 400
	svcImpl.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://b23.tv/loop"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}),
	}
	if _, err := kbSvc.ResolveExternalVideoURL(context.Background(), "https://b23.tv/loop"); err == nil {
		t.Fatal("expected error when exceeding 2 allowlisted redirect hops")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
		if !strings.Contains(err.Error(), "短链重定向次数过多") {
			t.Fatalf("unexpected error message: %v", err)
		}
	}

	// Safe transport blocks private/loopback/link-local/unspecified IPs at dial layer
	safeTransport := netguard.NewSafeTransport()
	for _, addr := range []string{"127.0.0.1:80", "10.0.0.1:80", "169.254.169.254:80", "0.0.0.0:80"} {
		if _, err := safeTransport.DialContext(context.Background(), "tcp", addr); err == nil {
			t.Fatalf("expected safeTransport to block non-public IP %s", addr)
		}
	}
}

func TestKBFolderWildcardCharactersNoCrossMatch(t *testing.T) {
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-wild", Name: "Wildcard KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10, Visibility: model.VisibilityDomain, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, t.TempDir(), "test-storage-secret")

	seed := []model.KBDocument{
		{KBAssetID: 1, FolderPath: "a_b", IsFolder: true, FileName: "a_b", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "axb", IsFolder: true, FileName: "axb", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "100%", IsFolder: true, FileName: "100%", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "100abc", IsFolder: true, FileName: "100abc", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "a_b", IsFolder: false, FileName: "under.md", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "axb", IsFolder: false, FileName: "cross.md", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "100%", IsFolder: false, FileName: "pct.md", UploaderID: 10},
		{KBAssetID: 1, FolderPath: "100abc", IsFolder: false, FileName: "other.md", UploaderID: 10},
	}
	for i := range seed {
		if err := kbRepo.CreateDocument(&seed[i]); err != nil {
			t.Fatalf("seed CreateDocument failed: %v", err)
		}
	}

	// Listing "a_b" must only return "under.md", not "cross.md"
	docsAB, err := kbSvc.ListDocumentsLazy(10, false, 1, "a_b", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazy a_b failed: %v", err)
	}
	if len(docsAB) != 1 || docsAB[0].FileName != "under.md" {
		t.Fatalf("expected only under.md under a_b, got %+v", docsAB)
	}

	// Listing "100%" must only return "pct.md", not "other.md"
	docsPct, err := kbSvc.ListDocumentsLazy(10, false, 1, "100%", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazy 100%% failed: %v", err)
	}
	if len(docsPct) != 1 || docsPct[0].FileName != "pct.md" {
		t.Fatalf("expected only pct.md under 100%%, got %+v", docsPct)
	}

	// Download preview for folder "a_b" must only count 1 file
	preview, err := kbSvc.GetDownloadPreview(10, false, 1, "folder", 0, "a_b", 0)
	if err != nil {
		t.Fatalf("GetDownloadPreview a_b failed: %v", err)
	}
	if preview.FileCount != 1 {
		t.Fatalf("expected 1 file in folder a_b preview, got %d", preview.FileCount)
	}

	// Renaming folder "100%" -> "200%" must not affect "100abc"
	if _, err := kbSvc.RenameDocument(10, false, 1, seed[2].ID, "200%"); err != nil {
		t.Fatalf("RenameDocument 100%% failed: %v", err)
	}
	docs100abc, err := kbSvc.ListDocumentsLazy(10, false, 1, "100abc", 0)
	if err != nil {
		t.Fatalf("ListDocumentsLazy 100abc failed: %v", err)
	}
	if len(docs100abc) != 1 || docs100abc[0].FileName != "other.md" {
		t.Fatalf("expected 100abc to remain untouched, got %+v", docs100abc)
	}
}

func TestVideoPlatformExtensionsAllowed(t *testing.T) {
	exts := []string{".douyin", ".youtube", ".niconico", ".vimeo", ".qq", ".youku"}
	for _, ext := range exts {
		if !textKBExts[ext] {
			t.Fatalf("expected %s to be in textKBExts", ext)
		}
		if got := kbMIMETypes[ext]; got != "text/plain; charset=utf-8" {
			t.Fatalf("expected kbMIMETypes[%s] = text/plain; charset=utf-8, got %q", ext, got)
		}
	}
}

func TestUploadDocuments_ArbitraryExtensionsAndSizeLimit(t *testing.T) {
	kbRepo := newMockFileKBRepo()
	assetRepo := &mockP1AssetRepo{
		assets: map[uint64]*model.AIAsset{
			1: {ID: 1, AssetCode: "kb-ext", Name: "Ext KB", AssetType: model.AssetTypeKB, DomainID: 5, OwnerID: 10, Visibility: model.VisibilityDomain, Status: model.AssetStatusPublished},
		},
	}
	domainRepo := &mockP1DomainRepo{
		members: map[uint64]map[uint64]string{
			5: {10: model.DomainRoleOwner},
		},
	}
	kbSvc := NewKBService(kbRepo, assetRepo, domainRepo, nil, nil, t.TempDir(), "test-storage-secret")

	arbitrary := []string{
		"motion.vmd", "readme.md", "notes.txt", "doc.pdf", "img.png", "main.go", "archive.zip", "vid.bili",
		"xss.html", "xss.htm", "xss.xhtml", "xss.svg",
		"evil.js", "evil.mjs", "shell.php", "shell.jsp", "shell.asp", "shell.aspx",
		"bin.exe", "run.bat", "run.cmd", "run.sh", "run.ps1", "lib.dll",
		"noext",
	}
	for _, name := range arbitrary {
		fh := makeSevenOTestFileHeader(t, "files", name, []byte("ok"))
		docs, err := kbSvc.UploadDocuments(10, false, 1, "", "", []*multipart.FileHeader{fh})
		if err != nil {
			t.Fatalf("expected UploadDocuments to allow %q, got %v", name, err)
		}
		if len(docs) != 1 || docs[0].FileName != name {
			t.Fatalf("unexpected uploaded doc for %q: %+v", name, docs)
		}
	}

	// Verify file size limit (10MB) is still enforced.
	oversized := bytes.Repeat([]byte("a"), maxKBFileSize+1)
	fhBig := makeSevenOTestFileHeader(t, "files", "huge.vmd", oversized)
	if _, err := kbSvc.UploadDocuments(10, false, 1, "", "", []*multipart.FileHeader{fhBig}); err == nil {
		t.Fatalf("expected UploadDocuments to reject oversized file > 10MB")
	} else {
		assertAppErrStatus(t, err, http.StatusBadRequest)
	}

	// Verify active web MIME types are neutralized on raw fetch.
	if !isDangerousActiveMIMEType("text/html; charset=utf-8") || !isDangerousActiveMIMEType("image/svg+xml") || !isDangerousActiveMIMEType("application/javascript") {
		t.Fatalf("expected active web MIME types to be flagged as dangerous")
	}
	if isDangerousActiveMIMEType("image/png") || isDangerousActiveMIMEType("application/pdf") {
		t.Fatalf("expected safe image/pdf MIME types not to be flagged")
	}
}

func TestGenerateRequestNo_Format(t *testing.T) {
	no := generateRequestNo()
	if !strings.HasPrefix(no, "APR-") || len(no) != len("APR-20060102150405-0000") {
		t.Fatalf("unexpected RequestNo format: %q", no)
	}
}
