package api

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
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

	entries, err := iterateArchive(record.Name, []byte(content))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "unsupported_format", err.Error(), nil)
		return
	}
	dest := destinationDir(record.Name)
	created := make([]storage.FileRecord, 0, len(entries))
	skippedDirs, total := 0, int64(0)
	seen := map[string]bool{}
	for _, entry := range entries {
		if len(created)+skippedDirs >= extractMaxEntries {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "archive has too many entries", map[string]any{"limit": extractMaxEntries})
			return
		}
		target, err := SanitizeRelPath(dest + "/" + entry.name)
		if err != nil {
			// 单条非法（穿越/空段）跳过，不连坐整个档。
			skippedDirs++
			continue
		}
		if seen[target] {
			skippedDirs++
			continue
		}
		seen[target] = true
		if int64(len(entry.content)) > importMaxBytes {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "archive entry exceeds the 200 MiB limit", map[string]any{"entry": entry.name, "size": int64(len(entry.content))})
			return
		}
		total += int64(len(entry.content))
		if total > extractMaxTotal {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "archive extracts past the 1 GiB total limit", nil)
			return
		}
		contentType := mime.TypeByExtension(strings.ToLower(path.Ext(target)))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		stored, err := s.storageService.PrepareProblemFile(r.Context(), actor.ID, slug, target, string(entry.content), strings.Split(contentType, ";")[0])
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		created = append(created, *stored)
	}
	if len(created) > 0 {
		if err := s.storageService.CommitProblemFiles(r.Context(), actor.ID, slug, uuid.New(), "extract", "解压题目文件", created, s.problemFileWriteGuard(actor.ID, slug)); err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"items": created, "skipped": skippedDirs})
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
	return strings.TrimSuffix(dir, "/") + "/" + base
}

type archiveEntry struct {
	name    string
	content []byte
}

// iterateArchive 以「扩展名优先、魔数兜底」识别格式，顺序产出全部常规
// 文件条目（目录条目跳过；内容读入内存，单条目上限在调用侧校验）。
func iterateArchive(name string, content []byte) ([]archiveEntry, error) {
	lower := strings.ToLower(name)
	var entries []archiveEntry
	add := func(entryName string, reader io.Reader) error {
		capped := io.LimitReader(reader, importMaxBytes+1)
		data, err := io.ReadAll(capped)
		if err != nil {
			return err
		}
		entries = append(entries, archiveEntry{name: entryName, content: data})
		return nil
	}

	switch {
	case strings.HasSuffix(lower, ".zip") || bytes.HasPrefix(content, []byte("PK\x03\x04")):
		reader, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			return nil, fmt.Errorf("bad zip archive: %w", err)
		}
		for _, f := range reader.File {
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			err = add(f.Name, rc)
			rc.Close()
			if err != nil {
				return nil, err
			}
		}
	case strings.HasSuffix(lower, ".7z") || bytes.HasPrefix(content, []byte("7z\xbc\xaf\x27\x1c")):
		reader, err := sevenzip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			return nil, fmt.Errorf("bad 7z archive: %w", err)
		}
		for _, f := range reader.File {
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			err = add(f.Name, rc)
			rc.Close()
			if err != nil {
				return nil, err
			}
		}
	case strings.HasSuffix(lower, ".rar") || bytes.HasPrefix(content, []byte("Rar!\x1a")):
		reader, err := rardecode.NewReader(bytes.NewReader(content))
		if err != nil {
			return nil, fmt.Errorf("bad rar archive: %w", err)
		}
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("bad rar archive: %w", err)
			}
			if header.IsDir {
				continue
			}
			if err := add(header.Name, reader); err != nil {
				return nil, err
			}
		}
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"),
		strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"),
		strings.HasSuffix(lower, ".tar"),
		len(content) >= 262 && bytes.HasPrefix(content[257:], []byte("ustar")):
		var stream io.Reader = bytes.NewReader(content)
		switch {
		case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
			gz, err := gzip.NewReader(stream)
			if err != nil {
				return nil, fmt.Errorf("bad gzip stream: %w", err)
			}
			defer gz.Close()
			stream = gz
		case strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"):
			xr, err := xz.NewReader(stream)
			if err != nil {
				return nil, fmt.Errorf("bad xz stream: %w", err)
			}
			stream = xr
		}
		tr := tar.NewReader(stream)
		for {
			header, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("bad tar archive: %w", err)
			}
			if header.Typeflag != tar.TypeReg {
				continue
			}
			if err := add(header.Name, tr); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("unsupported archive format (supported: zip, tar, tar.gz, tgz, tar.xz, 7z, rar)")
	}
	return entries, nil
}
