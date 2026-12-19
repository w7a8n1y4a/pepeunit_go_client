package pepeunit

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type UpdateCommand struct {
	Command    string `json:"command"`
	TagVersion string `json:"pu_tag_version"`
	AssetURL   string `json:"asset_url"`
	AssetName  string `json:"asset_name"`
}

func (u UpdateCommand) validate() error {
	if u.Command != "Update" || len(u.TagVersion) == 0 || len(u.TagVersion) > 4096 ||
		len(u.AssetName) == 0 || len(u.AssetName) > 4096 || len(u.AssetURL) == 0 || len(u.AssetURL) > 2048 {
		return errors.New("invalid V1 update command")
	}
	target, err := url.Parse(u.AssetURL)
	if err != nil || !validHTTP(target) {
		return errors.New("invalid update asset URL")
	}
	return nil
}

// PerformUpdate stages a V1 release asset and the matching environment before requesting a restart.
func (c *PepeunitClient) PerformUpdate(ctx context.Context, command UpdateCommand) error {
	if err := command.validate(); err != nil {
		return err
	}
	staged, err := c.stageUpdate(ctx, command)
	if err != nil || !staged || (c.config.Restart == nil && c.config.RestartMode == RestartModeNoRestart) {
		return err
	}
	return c.reset(ctx)
}

func (c *PepeunitClient) stageUpdate(ctx context.Context, command UpdateCommand) (bool, error) {
	c.transition.Lock()
	defer c.transition.Unlock()
	if c.restClient == nil {
		return false, errors.New("REST client is not enabled")
	}
	settings := c.GetSettings()
	if c.pendingTag != "" {
		if c.pendingTag == command.TagVersion {
			return true, nil
		}
		return false, errors.New("restart to activate the pending update before another installation")
	}
	if settings.PU_TAG_VERSION == command.TagVersion {
		return false, nil
	}
	staging, err := os.MkdirTemp("", "pepeunit-update-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(staging)
	asset := filepath.Join(staging, "asset")
	if err := c.restClient.DownloadUpdate(ctx, settings, command.AssetURL, asset); err != nil {
		return false, err
	}
	data, err := c.restClient.GetEnvironment(ctx, settings)
	if err != nil {
		return false, fmt.Errorf("download environment for the selected release: %w", err)
	}
	next, err := parseSettings(c.config.EnvFilePath, data)
	if err != nil {
		return false, err
	}
	if next.PU_TAG_VERSION != command.TagVersion {
		return false, errors.New("downloaded environment does not match the update tag")
	}
	if err := checkTransportSettings(next, true, c.mqttClient != nil); err != nil {
		return false, err
	}
	before, _ := settings.UnitUUID()
	after, _ := next.UnitUUID()
	if before != after {
		return false, errors.New("release environment identifies a different Unit")
	}
	nextEnv := filepath.Join(staging, "environment")
	if err := writeFileAtomic(nextEnv, data, 0600); err != nil {
		return false, err
	}
	envPath, err := filepath.Abs(c.config.EnvFilePath)
	if err != nil {
		return false, err
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(envPath))
	if err != nil {
		return false, err
	}
	envPath = filepath.Join(root, filepath.Base(envPath))

	files := []assetFile{{source: nextEnv, destination: envPath, mode: 0600}}
	if c.config.InstallUpdate != nil {
		if err := c.config.InstallUpdate(ctx, command, asset); err != nil {
			return false, err
		}
	} else {
		planned, err := c.planAsset(asset, command.AssetName, staging, root)
		if err != nil {
			return false, err
		}
		files = append(planned, files...)
	}
	if err := installFiles(ctx, files, staging); err != nil {
		return false, err
	}
	c.pendingTag = command.TagVersion
	return true, nil
}

func (c *PepeunitClient) planAsset(asset, name, staging, root string) ([]assetFile, error) {
	ext := strings.ToLower(name)
	switch {
	case strings.HasSuffix(ext, ".zip"), strings.HasSuffix(ext, ".tar"),
		strings.HasSuffix(ext, ".tar.gz"), strings.HasSuffix(ext, ".tgz"):
		directory := filepath.Join(staging, "files")
		if err := os.Mkdir(directory, 0700); err != nil {
			return nil, err
		}
		if err := extractAsset(asset, ext, directory); err != nil {
			return nil, err
		}
		protected := map[string]bool{
			filepath.Base(c.config.EnvFilePath): true, filepath.Base(c.config.LogFilePath): true,
			filepath.Base(c.config.IOTopicsFilePath): true, ".env": true, "io_topics.yml": true,
		}
		var files []assetFile
		err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return walkErr
			}
			if protected[entry.Name()] {
				return nil
			}
			rel, err := filepath.Rel(directory, path)
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			files = append(files, assetFile{source: path, destination: filepath.Join(root, rel), mode: info.Mode().Perm()})
			return nil
		})
		if err == nil && len(files) == 0 {
			err = errors.New("release archive does not contain program files")
		}
		return files, err
	default:
		program, err := os.Executable()
		if err != nil {
			return nil, err
		}
		program, err = filepath.EvalSymlinks(program)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(program)
		if err != nil {
			return nil, err
		}
		return []assetFile{{source: asset, destination: program, mode: info.Mode().Perm()}}, nil
	}
}

type assetFile struct {
	source      string
	destination string
	mode        fs.FileMode
	backup      string
	oldMode     fs.FileMode
}

func installFiles(ctx context.Context, files []assetFile, staging string) error {
	for i := range files {
		file := &files[i]
		if err := checkParentDirs(filepath.Dir(file.destination)); err != nil {
			return err
		}
		info, err := os.Lstat(file.destination)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("installation target is not a regular file: %s", file.destination)
		}
		file.oldMode = info.Mode().Perm()
		file.backup = filepath.Join(staging, fmt.Sprintf("backup-%d", i))
		if err := copyFileAtomic(file.destination, file.backup, 0600, info.Size()); err != nil {
			return err
		}
	}
	rollback := func(applied []assetFile, problem error) error {
		for i := len(applied) - 1; i >= 0; i-- {
			file := applied[i]
			var err error
			if file.backup == "" {
				err = os.Remove(file.destination)
			} else {
				err = copyFileAtomic(file.backup, file.destination, file.oldMode, maxAssetBytes)
			}
			if err != nil {
				problem = errors.Join(problem, fmt.Errorf("restore %s: %w", file.destination, err))
			}
		}
		return problem
	}
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return rollback(files[:i], err)
		}
		if err := copyFileAtomic(file.source, file.destination, file.mode, maxAssetBytes); err != nil {
			return rollback(files[:i], err)
		}
	}
	return nil
}

func checkParentDirs(directory string) error {
	parent := filepath.Dir(directory)
	if parent != directory {
		if err := checkParentDirs(parent); err != nil {
			return err
		}
	}
	info, err := os.Lstat(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("installation directory must not contain a symlink or file: %s", directory)
	}
	return nil
}

func archiveDestination(root, name string) (string, error) {
	for strings.HasPrefix(name, "./") {
		name = strings.TrimPrefix(name, "./")
	}
	name = strings.TrimSuffix(name, "/")
	if name == "" || name == "." {
		return root, nil
	}
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") || !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", errors.New("invalid asset archive path")
	}
	return filepath.Join(root, filepath.FromSlash(name)), nil
}

func extractAsset(asset, name, destination string) error {
	if strings.HasSuffix(name, ".zip") {
		return extractZip(asset, destination)
	}
	file, err := os.Open(asset)
	if err != nil {
		return err
	}
	defer file.Close()
	var input io.Reader = file
	if strings.HasSuffix(name, ".tgz") || strings.HasSuffix(name, ".tar.gz") {
		gzipInput, err := gzip.NewReader(file)
		if err != nil {
			return err
		}
		defer gzipInput.Close()
		input = gzipInput
	}
	reader := tar.NewReader(input)
	var total int64
	for {
		header, err := reader.Next()
		if err == io.EOF {
			// Consume the gzip trailer to validate the checksum of the whole archive.
			_, err := io.Copy(io.Discard, input)
			return err
		}
		if err != nil {
			return err
		}
		path, err := archiveDestination(destination, header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			total += header.Size
			if total > maxAssetBytes || header.Size < 0 {
				return errors.New("unpacked release asset exceeds the size limit")
			}
			if err := writeFromReaderAtomic(path, reader, fs.FileMode(header.Mode).Perm()|0600, header.Size); err != nil {
				return err
			}
		default:
			return errors.New("release archive must contain only regular files and directories")
		}
	}
}

func extractZip(asset, destination string) error {
	archive, err := zip.OpenReader(asset)
	if err != nil {
		return err
	}
	defer archive.Close()
	var total uint64
	for _, entry := range archive.File {
		path, err := archiveDestination(destination, entry.Name)
		if err != nil {
			return err
		}
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(path, 0755); err != nil {
				return err
			}
			continue
		}
		if !entry.Mode().IsRegular() || entry.UncompressedSize64 > maxAssetBytes-total {
			return errors.New("release archive contains an unsupported file or is too large")
		}
		total += entry.UncompressedSize64
		input, err := entry.Open()
		if err != nil {
			return err
		}
		err = writeFromReaderAtomic(path, input, entry.Mode().Perm()|0600, int64(entry.UncompressedSize64))
		_ = input.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *PepeunitClient) reset(ctx context.Context) error {
	c.mu.Lock()
	if c.resetRequested {
		c.mu.Unlock()
		return nil
	}
	c.resetRequested = true
	c.mu.Unlock()
	if c.config.Restart != nil || c.config.RestartMode != RestartModeNoRestart {
		c.logger.record(LogLevelCritical, "process", "restarting", true, true)
	}
	var err error
	if c.config.Restart != nil {
		err = c.config.Restart(ctx)
	} else {
		switch c.config.RestartMode {
		case RestartModeNoRestart:
			err = errors.New("restart is disabled")
		case RestartModeRestartExec:
			err = restartExec()
		case RestartModeRestartPopen:
			var executable string
			executable, err = os.Executable()
			if err == nil {
				command := exec.Command(executable, os.Args[1:]...)
				command.Stdout, command.Stderr, command.Stdin = os.Stdout, os.Stderr, os.Stdin
				if err = command.Start(); err == nil {
					os.Exit(0)
				}
			}
		}
	}
	if err != nil {
		c.mu.Lock()
		c.resetRequested = false
		c.mu.Unlock()
	}
	return err
}
