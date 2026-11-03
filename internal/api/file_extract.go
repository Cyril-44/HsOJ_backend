package api

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/bodgit/sevenzip"
	"github.com/google/uuid"
	"github.com/nwaples/rardecode/v2"
	"github.com/ulikunitz/xz"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

// 解压缩限额：条目数、单条目与总解压体积（字节）。单条目沿用导入上限
// （200 MiB）；总量 1 GiB 覆盖测试数据档的常规规模。
const (
	extractMaxEntries = 5000
	extractMaxTotal   = int64(1) << 30
)

// problemFileExtract 解压题目文件空间里的档（zip / tar / tar.gz / tgz /
// tar.xz / 7z / rar）到「档案所在目录 / 档名（去后缀）/」下。条目路径过
// SanitizeRelPath（拒绝 zip-slip），逐条写入 problem_file 空间并触发同路径
// 替换清理。
func (s *Server) problemFileExtract(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	fileID := fileParam(r)
	if _, err := uuid.Parse(fileID); err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid file id", nil)
		return
	}
	content, err := s.storageService.Get(r.Context(), fileID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	record, err := s.storageService.Record(fileID)
	if err != nil || record.Category != storage.ProblemFile || record.ProblemSlug != slug {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "file is not in this problem's space", nil)
		return
	}

	dest := destinationDir(record.Name)
	if !storage.ValidTreeEntryPath(dest) {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	created := make([]storage.FileRecord, 0)
	directories := map[string]bool{dest: true}
	filePaths := make(map[string]bool)
	seen := make(map[string]bool)
	skipped := 0
	budget := &archiveWalkBudget{}
	walkSkipped, walkErr := walkArchiveWithBudget(record.Name, []byte(content), true, budget, func(entry archiveEntry) error {
		relative := entry.name
		if entry.directory {
			relative = strings.TrimSuffix(relative, "/")
		}
		if relative == "" || strings.ContainsAny(relative, "\\\x00\r\n") {
			skipped++
			return nil
		}
		// Use the shared importer normalization, followed by the stricter tree
		// validator. No entry is published until the complete archive validates.
		target, pathErr := SanitizeRelPath(dest + "/" + relative)
		if pathErr != nil || !storage.ValidTreeEntryPath(target) {
			skipped++
			return nil
		}
		if seen[target] {
			skipped++
			return nil
		}
		seen[target] = true
		if entry.directory {
			directories[target] = true
			return nil
		}
		filePaths[target] = true
		contentType := mime.TypeByExtension(strings.ToLower(path.Ext(target)))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		stored, prepareErr := s.storageService.PrepareProblemFile(r.Context(), actor.ID, slug, target, string(entry.content), strings.Split(contentType, ";")[0])
		if prepareErr != nil {
			return prepareErr
		}
		created = append(created, *stored)
		return nil
	})
	skipped += walkSkipped
	if walkErr != nil {
		if errors.Is(walkErr, errArchiveLimit) {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "archive exceeds extraction limits", nil)
		} else if errors.Is(walkErr, errUnsupportedArchive) {
			httpx.Fail(w, r, http.StatusBadRequest, "unsupported_format", walkErr.Error(), nil)
		} else {
			s.writeStorageError(w, r, walkErr)
		}
		return
	}
	// Existing problem-file manifests represent explicit empty folders with
	// hidden .keep records. Add those markers after the streamed walk so normal
	// folders stay implicit and empty folders survive a fresh manifest.
	dirs := make([]string, 0, len(directories))
	for directory := range directories {
		dirs = append(dirs, directory)
	}
	sort.Strings(dirs)
	for _, directory := range dirs {
		hasFile := false
		for filePath := range filePaths {
			if strings.HasPrefix(filePath, directory+"/") {
				hasFile = true
				break
			}
		}
		markerPath := path.Join(directory, ".keep")
		if hasFile || filePaths[markerPath] {
			continue
		}
		if len(created) >= extractMaxEntries {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "archive has too many entries", map[string]any{"limit": extractMaxEntries})
			return
		}
		marker, err := s.storageService.PrepareProblemFile(r.Context(), actor.ID, slug, markerPath, "", "text/plain")
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		created = append(created, *marker)
	}
	if len(created) > extractMaxEntries {
		httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "archive has too many entries", map[string]any{"limit": extractMaxEntries})
		return
	}
	// File paths cannot be ancestors of each other. Reject the entire archive;
	// CommitProblemFiles runs only after every member and path is validated.
	for filePath := range filePaths {
		for parent := path.Dir(filePath); parent != "."; parent = path.Dir(parent) {
			if filePaths[parent] {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
		}
	}
	if err := s.storageService.CommitProblemFiles(r.Context(), actor.ID, slug, uuid.New(), "extract", "解压题目文件", created, s.problemFileWriteGuard(actor.ID, slug)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"items": created, "skipped": skipped})
}

// destinationDir 档案解压目标：所在目录 + 档名去掉全部档后缀。
func destinationDir(archivePath string) string {
	dir, base := path.Split(archivePath)
	for _, suffix := range []string{".zip", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar", ".7z", ".rar"} {
		if strings.EqualFold(base, suffix) {
			break
		}
		if strings.HasSuffix(strings.ToLower(base), suffix) {
			base = base[:len(base)-len(suffix)]
			break
		}
	}
	base = strings.TrimSuffix(base, path.Ext(base))
	if base == "" {
		base = "extracted"
	}
	parent := strings.TrimSuffix(dir, "/")
	if parent == "" {
		return base
	}
	return path.Join(parent, base)
}

type archiveEntry struct {
	name      string
	content   []byte
	directory bool
}

var errArchiveLimit = fmt.Errorf("archive extraction limit exceeded")
var errUnsupportedArchive = errors.New("unsupported or malformed archive")

// walkArchive counts all archive members and enforces both per-file and
// aggregate decompressed byte caps while the reader is producing bytes. A
// visitor can stage immutable objects as each file arrives; callers must only
// publish their tree after this function returns successfully.
func walkArchive(name string, content []byte, includeDirectories bool, visit func(archiveEntry) error) (int, error) {
	return walkArchiveWithBudget(name, content, includeDirectories, &archiveWalkBudget{}, visit)
}

type archiveWalkBudget struct {
	members  int
	expanded int64
}

func walkArchiveWithBudget(name string, content []byte, includeDirectories bool, budget *archiveWalkBudget, visit func(archiveEntry) error) (int, error) {
	lower := strings.ToLower(name)
	skipped := 0
	visitMember := func(entry archiveEntry, reader io.Reader) error {
		budget.members++
		if budget.members > extractMaxEntries {
			return errArchiveLimit
		}
		if entry.directory {
			if includeDirectories {
				return visit(entry)
			}
			return nil
		}
		remaining := extractMaxTotal - budget.expanded
		if remaining < 0 {
			return errArchiveLimit
		}
		limit := min(int64(importMaxBytes), remaining)
		data, err := io.ReadAll(io.LimitReader(reader, limit+1))
		if err != nil {
			return fmt.Errorf("%w: cannot read archive entry: %v", errUnsupportedArchive, err)
		}
		if int64(len(data)) > limit {
			return errArchiveLimit
		}
		budget.expanded += int64(len(data))
		entry.content = data
		return visit(entry)
	}
	visitSkipped := func() error {
		budget.members++
		if budget.members > extractMaxEntries {
			return errArchiveLimit
		}
		skipped++
		return nil
	}

	switch {
	case strings.HasSuffix(lower, ".zip") || bytes.HasPrefix(content, []byte("PK\x03\x04")):
		reader, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			return skipped, fmt.Errorf("%w: bad zip archive: %v", errUnsupportedArchive, err)
		}
		for _, f := range reader.File {
			if f.FileInfo().IsDir() {
				if err := visitMember(archiveEntry{name: f.Name, directory: true}, nil); err != nil {
					return skipped, err
				}
				continue
			}
			if !f.Mode().IsRegular() {
				if err := visitSkipped(); err != nil {
					return skipped, err
				}
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return skipped, fmt.Errorf("%w: bad zip member: %v", errUnsupportedArchive, err)
			}
			err = visitMember(archiveEntry{name: f.Name}, rc)
			closeErr := rc.Close()
			if err != nil {
				return skipped, err
			}
			if closeErr != nil {
				return skipped, fmt.Errorf("%w: bad zip member: %v", errUnsupportedArchive, closeErr)
			}
		}
	case strings.HasSuffix(lower, ".7z") || bytes.HasPrefix(content, []byte("7z\xbc\xaf\x27\x1c")):
		reader, err := sevenzip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			return skipped, fmt.Errorf("%w: bad 7z archive: %v", errUnsupportedArchive, err)
		}
		for _, f := range reader.File {
			if f.FileInfo().IsDir() {
				if err := visitMember(archiveEntry{name: f.Name, directory: true}, nil); err != nil {
					return skipped, err
				}
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return skipped, fmt.Errorf("%w: bad 7z member: %v", errUnsupportedArchive, err)
			}
			err = visitMember(archiveEntry{name: f.Name}, rc)
			closeErr := rc.Close()
			if err != nil {
				return skipped, err
			}
			if closeErr != nil {
				return skipped, fmt.Errorf("%w: bad 7z member: %v", errUnsupportedArchive, closeErr)
			}
		}
	case strings.HasSuffix(lower, ".rar") || bytes.HasPrefix(content, []byte("Rar!\x1a")):
		reader, err := rardecode.NewReader(bytes.NewReader(content))
		if err != nil {
			return skipped, fmt.Errorf("%w: bad rar archive: %v", errUnsupportedArchive, err)
		}
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return skipped, fmt.Errorf("%w: bad rar archive: %v", errUnsupportedArchive, err)
			}
			if header.IsDir {
				if err := visitMember(archiveEntry{name: header.Name, directory: true}, nil); err != nil {
					return skipped, err
				}
				continue
			}
			if err := visitMember(archiveEntry{name: header.Name}, reader); err != nil {
				return skipped, err
			}
		}
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"),
		strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"),
		strings.HasSuffix(lower, ".tar"),
		len(content) >= 262 && bytes.HasPrefix(content[257:], []byte("ustar")):
		var stream io.Reader = bytes.NewReader(content)
		var gz *gzip.Reader
		var err error
		switch {
		case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
			gz, err = gzip.NewReader(stream)
			if err != nil {
				return skipped, fmt.Errorf("%w: bad gzip stream: %v", errUnsupportedArchive, err)
			}
			stream = gz
		case strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"):
			xr, err := xz.NewReader(stream)
			if err != nil {
				return skipped, fmt.Errorf("%w: bad xz stream: %v", errUnsupportedArchive, err)
			}
			stream = xr
		}
		// tar.Reader internally consumes PAX metadata as well as file bytes.
		// Cap its decompressed input too, so a metadata bomb cannot bypass the
		// entry payload budget while Next parses headers.
		sourceBudget := &archiveBudgetReader{reader: stream, limit: extractMaxTotal + (32 << 20)}
		tr := tar.NewReader(sourceBudget)
		for {
			header, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				if errors.Is(err, errArchiveLimit) {
					return skipped, errArchiveLimit
				}
				return skipped, fmt.Errorf("%w: bad tar archive: %v", errUnsupportedArchive, err)
			}
			switch header.Typeflag {
			case tar.TypeDir:
				if err := visitMember(archiveEntry{name: header.Name, directory: true}, nil); err != nil {
					return skipped, err
				}
			case tar.TypeReg, tar.TypeRegA:
				if err := visitMember(archiveEntry{name: header.Name}, tr); err != nil {
					return skipped, err
				}
			default:
				if err := visitSkipped(); err != nil {
					return skipped, err
				}
			}
		}
		if sourceBudget.exceeded {
			return skipped, errArchiveLimit
		}
		if gz != nil {
			if err := gz.Close(); err != nil {
				return skipped, err
			}
		}
	default:
		return skipped, fmt.Errorf("%w: supported formats are zip, tar, tar.gz, tgz, tar.xz, 7z, rar", errUnsupportedArchive)
	}
	return skipped, nil
}

type archiveBudgetReader struct {
	reader   io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (r *archiveBudgetReader) Read(p []byte) (int, error) {
	remaining := r.limit - r.read
	if remaining < 0 {
		r.exceeded = true
		return 0, errArchiveLimit
	}
	if int64(len(p)) > remaining+1 {
		p = p[:remaining+1]
	}
	n, err := r.reader.Read(p)
	r.read += int64(n)
	if r.read > r.limit {
		r.exceeded = true
		return n, errArchiveLimit
	}
	return n, err
}
