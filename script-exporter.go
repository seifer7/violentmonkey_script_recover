package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const appVersion = "1.00"

var errScanStopped = errors.New("scan stopped")

const interactiveSelectAllToken = "__save_all__"

func main() {
	printStartupBanner()

	dbPath := flag.String("db", "", "Path to a LevelDB folder or Chrome profile directory")
	outDir := flag.String("out", "scripts", "Directory where .user.js files will be written")
	showVersion := flag.Bool("version", false, "Show version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("violentmonkey-script-exporter v%s\n", appVersion)
		return
	}

	if len(os.Args) == 1 {
		flag.Usage()
		state := &interactiveScanState{}
		for {
			selectedDBPath, ok := promptAndRunInteractiveSelection(state)
			if !ok {
				fmt.Println("exiting.")
				os.Exit(0)
			}

			if selectedDBPath == interactiveSelectAllToken {
				matches := state.matchesForMode(state.lastMode)
				if len(matches) == 0 {
					fmt.Println("No locations available to export.")
					continue
				}

				fmt.Printf("Saving all %d location(s)...\n", len(matches))
				for i, match := range matches {
					fmt.Printf("[%d/%d] exporting from %s\n", i+1, len(matches), match)
					if err := runExport(match, *outDir); err != nil {
						fmt.Printf("export failed for %s: %v\n", match, err)
					}
				}

				fmt.Println()
				fmt.Println("Save-all run complete. Returning to scan menu...")
				fmt.Println()
				continue
			}

			if err := runExport(selectedDBPath, *outDir); err != nil {
				fmt.Printf("export failed: %v\n", err)
			} else {
				fmt.Println()
				fmt.Println("Export finished. Returning to scan menu...")
				fmt.Println()
			}
		}
	}

	if *dbPath == "" {
		fmt.Println("-db is required. You can specify a Chrome profile directory with -db.")
		fmt.Println("Example: -db \"C:\\Users\\<you>\\AppData\\Local\\Google\\Chrome\\User Data\\Default\"")
		flag.Usage()
		os.Exit(2)
	}

	if err := runExport(*dbPath, *outDir); err != nil {
		log.Fatal(err)
	}
}

func printStartupBanner() {
	fmt.Println("Violentmonkey Script Exporter by Seifer7")
	fmt.Printf("Version %s\n", appVersion)
	fmt.Println()
}

type scanMode string

const (
	scanModeStandard scanMode = "standard"
	scanModeMedium   scanMode = "medium"
	scanModeFull     scanMode = "full"
)

type interactiveScanState struct {
	started        bool
	lastMode       scanMode
	standardCached bool
	mediumCached   bool
	fullCached     bool
	standard       []string
	medium         []string
	full           []string
	mediumScanDone bool
}

func runExport(inputPath, outDir string) error {
	resolvedDBPath, err := resolveDBPath(inputPath)
	if err != nil {
		return err
	}

	db, clonedPath, err := openDatabase(resolvedDBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	if clonedPath != "" {
		defer os.RemoveAll(filepath.Dir(clonedPath))
		fmt.Printf("info: source db was locked, exporting from snapshot %s\n", clonedPath)
	}

	if err := os.MkdirAll(outDir, 0755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}

	iter := db.NewIterator(util.BytesPrefix([]byte("code:")), nil)
	defer iter.Release()

	exported := 0
	for iter.Next() {
		key := string(iter.Key())
		scriptContent := normalizeScriptContent(iter.Value())
		scriptName := extractScriptName(scriptContent)
		safeName := sanitizeFileName(scriptName)

		filePath, err := nextAvailablePath(outDir, safeName, ".user.js")
		if err != nil {
			return fmt.Errorf("allocate output file for key %q: %w", key, err)
		}

		if err := os.WriteFile(filePath, []byte(scriptContent), 0644); err != nil {
			return fmt.Errorf("write script for key %q: %w", key, err)
		}

		exported++
		fmt.Printf("exported %s -> %s\n", key, filepath.Base(filePath))
	}

	if err := iter.Error(); err != nil {
		return fmt.Errorf("iterator error: %w", err)
	}

	fmt.Printf("done: exported %d script(s) into %s\n", exported, outDir)
	return nil
}

func resolveDBPath(inputPath string) (string, error) {
	resolvedDBPath := inputPath
	if !isLikelyLevelDBDir(resolvedDBPath) {
		fallbackPath := filepath.Join(
			inputPath,
			"Local Extension Settings",
			"jinjaccalgkegednnccohejagnlnfdag",
		)
		if !isLikelyLevelDBDir(fallbackPath) {
			return "", fmt.Errorf("neither path looks like a LevelDB directory: %s or %s", resolvedDBPath, fallbackPath)
		}
		resolvedDBPath = fallbackPath
	}
	return resolvedDBPath, nil
}

func isLikelyLevelDBDir(path string) bool {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}

	hasCurrent := false
	hasManifest := false
	hasData := false

	for _, entry := range entries {
		name := entry.Name()
		if name == "CURRENT" {
			hasCurrent = true
		}
		if strings.HasPrefix(name, "MANIFEST-") {
			hasManifest = true
		}
		if strings.HasSuffix(name, ".ldb") || strings.HasSuffix(name, ".sst") || strings.HasPrefix(name, "LOG") {
			hasData = true
		}
	}

	return hasCurrent && hasManifest && hasData
}

func promptAndRunInteractiveSelection(state *interactiveScanState) (string, bool) {
	reader := bufio.NewReader(os.Stdin)
	if !state.started {
		for {
			fmt.Println()
			fmt.Print("Press 's' to automatically scan for Violentmonkey storage locations, or 'x' to exit: ")
			choice, err := reader.ReadString('\n')
			if err != nil {
				return "", false
			}

			trimmedChoice := strings.ToLower(strings.TrimSpace(choice))
			if trimmedChoice == "x" {
				return "", false
			}
			if trimmedChoice != "s" {
				fmt.Println("Invalid option. Please try again.")
				continue
			}

			break
		}

		fmt.Println("Running fast scan in common browser profile locations...")
		state.standard = findViolentmonkeyStorageDirsFast()
		state.standardCached = true
		state.lastMode = scanModeStandard
		state.started = true
		fmt.Printf("Fast scan complete. Found %d location(s).\n", len(state.standard))
		fmt.Println()
	}

	for {
		matches := state.matchesForMode(state.lastMode)
		if matches == nil {
			matches = []string{}
		}

		if len(matches) > 0 {
			fmt.Println("Found locations:")
			for i, p := range matches {
				fmt.Printf("  %d. %s\n", i+1, p)
			}
			fmt.Println()
			switch state.lastMode {
			case scanModeFull:
				fmt.Printf("Select [1-%d], type 'a' to save all, 's' for standard scan (~5 seconds), 'm' for medium scan (~30 seconds), or 'x' to exit: ", len(matches))
			case scanModeMedium:
				fmt.Printf("Select [1-%d], type 'a' to save all, 's' for standard scan (~5 seconds), 'f' for full scan (up to hours), or 'x' to exit: ", len(matches))
			default:
				fmt.Printf("Select [1-%d], type 'a' to save all, 'm' for medium scan (~30 seconds), 'f' for full scan (up to hours), or 'x' to exit: ", len(matches))
			}
		} else {
			fmt.Println()
			switch state.lastMode {
			case scanModeFull:
				fmt.Print("No locations found in full scan. Type 'x' to exit: ")
			case scanModeMedium:
				fmt.Print("No locations found in medium scan. Type 's' for standard scan (~5 seconds), 'f' for full scan (up to hours), or 'x' to exit: ")
			default:
				fmt.Print("No locations found in fast scan. Type 'm' for medium scan (~30 seconds), 'f' for full scan (up to hours), or 'x' to exit: ")
			}
		}

		input, err := reader.ReadString('\n')
		if err != nil {
			return "", false
		}

		trimmed := strings.ToLower(strings.TrimSpace(input))
		if trimmed == "x" {
			if len(matches) > 0 {
				fmt.Println("Exiting interactive mode.")
			}
			return "", false
		}

		if trimmed == "a" {
			if len(matches) > 0 {
				return interactiveSelectAllToken, true
			}
			fmt.Println("Invalid option. Please try again.")
			continue
		}

		if trimmed == "s" {
			fmt.Println()
			fmt.Println("Returning to standard scan in common browser profile locations...")
			state.standard = findViolentmonkeyStorageDirsFast()
			state.standardCached = true
			state.lastMode = scanModeStandard
			fmt.Printf("Standard scan complete. Found %d location(s).\n", len(state.standard))
			fmt.Println()
			state.mediumScanDone = false
			continue
		}

		if trimmed == "m" {
			fmt.Println()
			fmt.Println("Starting medium scan inside home directory. This should take around 30 seconds...")
			state.medium = findViolentmonkeyStorageDirsMedium()
			state.mediumCached = true
			state.lastMode = scanModeMedium
			fmt.Printf("Medium scan complete. Found %d location(s).\n", len(state.medium))
			fmt.Println()
			state.mediumScanDone = true
			continue
		}

		if trimmed == "f" {
			fmt.Println()
			fmt.Println("Starting full scan across all available drives. This can take a long time... (up to hours on large drives)")
			state.full = findViolentmonkeyStorageDirsFull()
			state.fullCached = true
			state.lastMode = scanModeFull
			fmt.Printf("Full scan complete. Found %d location(s).\n", len(state.full))
			fmt.Println()
			continue
		}

		idx, err := strconv.Atoi(trimmed)
		if err != nil || idx < 1 || idx > len(matches) {
			fmt.Println("Invalid option. Please try again.")
			continue
		}

		return matches[idx-1], true
	}
}

func (s *interactiveScanState) matchesForMode(mode scanMode) []string {
	switch mode {
	case scanModeMedium:
		if s.mediumCached {
			return s.medium
		}
	case scanModeFull:
		if s.fullCached {
			return s.full
		}
	default:
		if s.standardCached {
			return s.standard
		}
	}
	return nil
}

func findViolentmonkeyStorageDirsFast() []string {
	const extensionID = "jinjaccalgkegednnccohejagnlnfdag"
	seen := map[string]struct{}{}
	var results []string

	commonUserDataRoots, directProfileRoots := commonBrowserRootsForCurrentOS()

	for _, root := range commonUserDataRoots {
		results = append(results, findInBrowserUserDataRoot(root, extensionID, seen)...)
	}

	for _, root := range directProfileRoots {
		candidate := filepath.Join(root, "Local Extension Settings", extensionID)
		if isLikelyLevelDBDir(candidate) {
			if _, ok := seen[candidate]; !ok {
				seen[candidate] = struct{}{}
				results = append(results, candidate)
			}
		}
	}

	sort.Strings(results)
	return results
}

func commonBrowserRootsForCurrentOS() ([]string, []string) {
	switch runtime.GOOS {
	case "windows":
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			return nil, nil
		}

		userDataRoots := []string{
			filepath.Join(localAppData, "Google", "Chrome", "User Data"),
			filepath.Join(localAppData, "Google", "Chrome Beta", "User Data"),
			filepath.Join(localAppData, "Google", "Chrome Dev", "User Data"),
			filepath.Join(localAppData, "Google", "Chrome SxS", "User Data"),
			filepath.Join(localAppData, "Microsoft", "Edge", "User Data"),
			filepath.Join(localAppData, "Microsoft", "Edge Beta", "User Data"),
			filepath.Join(localAppData, "Microsoft", "Edge Dev", "User Data"),
			filepath.Join(localAppData, "Microsoft", "Edge SxS", "User Data"),
			filepath.Join(localAppData, "BraveSoftware", "Brave-Browser", "User Data"),
			filepath.Join(localAppData, "BraveSoftware", "Brave-Browser-Beta", "User Data"),
			filepath.Join(localAppData, "BraveSoftware", "Brave-Browser-Nightly", "User Data"),
			filepath.Join(localAppData, "Chromium", "User Data"),
			filepath.Join(localAppData, "Vivaldi", "User Data"),
			filepath.Join(localAppData, "Vivaldi", "User Data", "Snapshot"),
			filepath.Join(localAppData, "Yandex", "YandexBrowser", "User Data"),
			filepath.Join(localAppData, "CocCoc", "Browser", "User Data"),
			filepath.Join(localAppData, "Naver", "Naver Whale", "User Data"),
			filepath.Join(localAppData, "Epic Privacy Browser", "User Data"),
			filepath.Join(localAppData, "Iridium", "User Data"),
			filepath.Join(localAppData, "Comodo", "Dragon", "User Data"),
			filepath.Join(localAppData, "Slimjet", "User Data"),
			filepath.Join(localAppData, "CentBrowser", "User Data"),
			filepath.Join(localAppData, "7Star", "7Star", "User Data"),
			filepath.Join(localAppData, "uCozMedia", "Uran", "User Data"),
			filepath.Join(localAppData, "Torch", "User Data"),
			filepath.Join(localAppData, "Avast Software", "Browser", "User Data"),
			filepath.Join(localAppData, "AVG", "Browser", "User Data"),
			filepath.Join(localAppData, "Thorium", "User Data"),
			filepath.Join(localAppData, "Sidekick", "User Data"),
			filepath.Join(localAppData, "Wavebox", "User Data"),
			filepath.Join(localAppData, "Polypane", "User Data"),
			filepath.Join(localAppData, "Packages", "TheBrowserCompany.Arc_ttt1ap7aakyb4", "LocalCache", "Local", "Arc", "User Data"),
		}

		directProfileRoots := []string{
			filepath.Join(localAppData, "Opera Software", "Opera Stable"),
			filepath.Join(localAppData, "Opera Software", "Opera GX Stable"),
			filepath.Join(localAppData, "Opera Software", "Opera Developer"),
			filepath.Join(localAppData, "Opera Software", "Opera Next"),
			filepath.Join(localAppData, "Opera Software", "Opera Beta"),
			filepath.Join(localAppData, "Opera Software", "Opera Neon"),
		}

		return userDataRoots, directProfileRoots

	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil
		}

		appSupport := filepath.Join(home, "Library", "Application Support")
		userDataRoots := []string{
			filepath.Join(appSupport, "Google", "Chrome"),
			filepath.Join(appSupport, "Google", "Chrome Beta"),
			filepath.Join(appSupport, "Google", "Chrome Dev"),
			filepath.Join(appSupport, "Google", "Chrome Canary"),
			filepath.Join(appSupport, "Chromium"),
			filepath.Join(appSupport, "Microsoft Edge"),
			filepath.Join(appSupport, "Microsoft Edge Beta"),
			filepath.Join(appSupport, "Microsoft Edge Dev"),
			filepath.Join(appSupport, "BraveSoftware", "Brave-Browser"),
			filepath.Join(appSupport, "BraveSoftware", "Brave-Browser-Beta"),
			filepath.Join(appSupport, "BraveSoftware", "Brave-Browser-Nightly"),
			filepath.Join(appSupport, "Vivaldi"),
			filepath.Join(appSupport, "Yandex", "YandexBrowser"),
			filepath.Join(appSupport, "Naver", "Whale"),
			filepath.Join(appSupport, "Sidekick"),
			filepath.Join(appSupport, "Wavebox"),
			filepath.Join(appSupport, "Polypane"),
		}

		directProfileRoots := []string{
			filepath.Join(appSupport, "com.operasoftware.Opera"),
			filepath.Join(appSupport, "com.operasoftware.OperaDeveloper"),
			filepath.Join(appSupport, "com.operasoftware.OperaNext"),
			filepath.Join(appSupport, "com.operasoftware.OperaBeta"),
			filepath.Join(appSupport, "com.operasoftware.OperaNeon"),
		}

		return userDataRoots, directProfileRoots

	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil
		}

		configRoot := filepath.Join(home, ".config")
		userDataRoots := []string{
			filepath.Join(configRoot, "google-chrome"),
			filepath.Join(configRoot, "google-chrome-beta"),
			filepath.Join(configRoot, "google-chrome-unstable"),
			filepath.Join(configRoot, "chromium"),
			filepath.Join(configRoot, "microsoft-edge"),
			filepath.Join(configRoot, "microsoft-edge-beta"),
			filepath.Join(configRoot, "microsoft-edge-dev"),
			filepath.Join(configRoot, "BraveSoftware", "Brave-Browser"),
			filepath.Join(configRoot, "BraveSoftware", "Brave-Browser-Beta"),
			filepath.Join(configRoot, "BraveSoftware", "Brave-Browser-Nightly"),
			filepath.Join(configRoot, "vivaldi"),
			filepath.Join(configRoot, "vivaldi-snapshot"),
			filepath.Join(configRoot, "thorium"),
			filepath.Join(configRoot, "Sidekick"),
			filepath.Join(configRoot, "Wavebox"),
		}

		directProfileRoots := []string{
			filepath.Join(configRoot, "opera"),
			filepath.Join(configRoot, "opera-beta"),
			filepath.Join(configRoot, "opera-developer"),
		}

		return userDataRoots, directProfileRoots
	}
}

func findInBrowserUserDataRoot(root, extensionID string, seen map[string]struct{}) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}

	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		candidate := filepath.Join(root, entry.Name(), "Local Extension Settings", extensionID)
		if !isLikelyLevelDBDir(candidate) {
			continue
		}

		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		out = append(out, candidate)
	}

	return out
}

func findViolentmonkeyStorageDirsMedium() []string {
	const targetName = "jinjaccalgkegednnccohejagnlnfdag"
	seen := map[string]struct{}{}
	var results []string
	usedNative := false

	if runtime.GOOS == "windows" {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			return nil
		}

		if nativeResults, ok := findViolentmonkeyStorageDirsMediumWindowsNative(localAppData, targetName, seen); ok {
			results = append(results, nativeResults...)
			usedNative = true
		}

		if !usedNative {
			results = append(results, findViolentmonkeyStorageDirsMediumWalk([]string{localAppData}, targetName, seen)...)
		}
	} else {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil
		}

		if nativeResults, ok := findViolentmonkeyStorageDirsMediumLinuxNative(home, targetName, seen); ok {
			results = append(results, nativeResults...)
			usedNative = true
		}

		if !usedNative {
			results = append(results, findViolentmonkeyStorageDirsMediumWalk([]string{home}, targetName, seen)...)
		}
	}

	sort.Strings(results)
	return results
}

func findViolentmonkeyStorageDirsMediumWindowsNative(root, targetName string, seen map[string]struct{}) ([]string, bool) {
	if _, err := exec.LookPath("cmd"); err != nil {
		return nil, false
	}

	cmd := exec.Command("cmd", "/c", "dir", "/s", "/b", "/ad", filepath.Join(root, targetName))
	output, err := cmd.Output()
	if err != nil {
		return nil, false
	}

	var results []string
	for _, line := range strings.Split(string(output), "\n") {
		path := strings.TrimSpace(line)
		if path == "" {
			continue
		}
		if !isLikelyLevelDBDir(path) {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		results = append(results, path)
	}

	return results, true
}

func findViolentmonkeyStorageDirsMediumLinuxNative(root, targetName string, seen map[string]struct{}) ([]string, bool) {
	if _, err := exec.LookPath("find"); err != nil {
		return nil, false
	}

	cmd := exec.Command("find", root, "-type", "d", "-name", targetName)
	output, err := cmd.Output()
	if err != nil {
		return nil, false
	}

	var results []string
	for _, line := range strings.Split(string(output), "\n") {
		path := strings.TrimSpace(line)
		if path == "" {
			continue
		}
		if !isLikelyLevelDBDir(path) {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		results = append(results, path)
	}

	return results, true
}

func findViolentmonkeyStorageDirsMediumWalk(roots []string, targetName string, seen map[string]struct{}) []string {
	var results []string

	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() {
				return nil
			}

			if strings.EqualFold(d.Name(), targetName) {
				if isLikelyLevelDBDir(path) {
					if _, ok := seen[path]; !ok {
						seen[path] = struct{}{}
						results = append(results, path)
					}
				}
				return filepath.SkipDir
			}

			return nil
		})
	}

	return results
}

func findViolentmonkeyStorageDirsFull() []string {
	const targetName = "jinjaccalgkegednnccohejagnlnfdag"
	seen := map[string]struct{}{}
	var results []string
	stopCh := make(chan struct{})
	interruptCh := make(chan os.Signal, 1)
	var interrupted atomic.Bool

	signal.Notify(interruptCh, os.Interrupt)
	defer signal.Stop(interruptCh)

	go func() {
		<-interruptCh
		if interrupted.CompareAndSwap(false, true) {
			close(stopCh)
			fmt.Println("\nInterrupt received. Stopping full scan and returning partial results...")
		}
	}()

	if runtime.GOOS == "windows" {
		if nativeResults, ok := findViolentmonkeyStorageDirsFullWindowsNative(targetName, seen, stopCh); ok {
			results = append(results, nativeResults...)
			sort.Strings(results)
			return results
		}
	} else {
		if nativeResults, ok := findViolentmonkeyStorageDirsFullLinuxNative(targetName, seen, stopCh); ok {
			results = append(results, nativeResults...)
			sort.Strings(results)
			return results
		}
	}

	if interrupted.Load() {
		sort.Strings(results)
		return results
	}

	results = append(results, findViolentmonkeyStorageDirsFullWalk(fullScanFallbackRoots(), targetName, seen, stopCh)...)

	sort.Strings(results)
	return results
}

func findViolentmonkeyStorageDirsFullWindowsNative(targetName string, seen map[string]struct{}, stopCh <-chan struct{}) ([]string, bool) {
	if _, err := exec.LookPath("cmd"); err != nil {
		return nil, false
	}

	var results []string
	usable := false

	for _, root := range windowsRoots() {
		select {
		case <-stopCh:
			return results, true
		default:
		}

		fmt.Printf("Searching drive %s with native scan...\n", root)
		cmd := exec.Command("cmd", "/c", "dir", "/s", "/b", "/ad", filepath.Join(root, targetName))
		output, err, aborted := runCommandWithSpinner(cmd, fmt.Sprintf("Scanning %s", root), stopCh)
		if aborted {
			usable = true
			return results, true
		}
		if err != nil {
			continue
		}
		usable = true

		for _, line := range strings.Split(string(output), "\n") {
			path := strings.TrimSpace(line)
			if path == "" {
				continue
			}
			if !isLikelyLevelDBDir(path) {
				continue
			}
			if _, ok := seen[path]; ok {
				continue
			}
			seen[path] = struct{}{}
			results = append(results, path)
		}
	}

	if !usable {
		return nil, false
	}

	return results, true
}

func findViolentmonkeyStorageDirsFullLinuxNative(targetName string, seen map[string]struct{}, stopCh <-chan struct{}) ([]string, bool) {
	if _, err := exec.LookPath("find"); err != nil {
		return nil, false
	}

	cmd := exec.Command("find", "/", "-type", "d", "-name", targetName)
	output, err, aborted := runCommandWithSpinner(cmd, "Scanning / with find", stopCh)

	var results []string
	for _, line := range strings.Split(string(output), "\n") {
		path := strings.TrimSpace(line)
		if path == "" || !strings.HasPrefix(path, "/") {
			continue
		}
		if !isLikelyLevelDBDir(path) {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		results = append(results, path)
	}

	if aborted {
		return results, true
	}

	if err != nil && len(results) == 0 {
		return nil, false
	}

	return results, true
}

func runCommandWithSpinner(cmd *exec.Cmd, message string, stopCh <-chan struct{}) ([]byte, error, bool) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, err, false
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	frames := []string{"|", "/", "-", "\\"}
	i := 0
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case err := <-waitCh:
			fmt.Print("\r\x1b[K")
			out := append(stdout.Bytes(), stderr.Bytes()...)
			return out, err, false
		case <-ticker.C:
			fmt.Printf("\r%s %s", message, frames[i%len(frames)])
			i++
		case <-stopCh:
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-waitCh
			fmt.Print("\r\x1b[K")
			out := append(stdout.Bytes(), stderr.Bytes()...)
			return out, context.Canceled, true
		}
	}
}

func fullScanFallbackRoots() []string {
	if runtime.GOOS == "windows" {
		return windowsRoots()
	}

	return []string{"/"}
}

func findViolentmonkeyStorageDirsFullWalk(roots []string, targetName string, seen map[string]struct{}, stopCh <-chan struct{}) []string {
	var results []string
	lastProgressUpdate := time.Time{}
	progressAnchorSet := false

	for _, root := range roots {
		select {
		case <-stopCh:
			if progressAnchorSet {
				fmt.Print("\x1b[u\x1b[J")
			}
			fmt.Println()
			return results
		default:
		}

		walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			select {
			case <-stopCh:
				return errScanStopped
			default:
			}

			if err != nil {
				return nil
			}

			now := time.Now()
			if lastProgressUpdate.IsZero() || now.Sub(lastProgressUpdate) >= 200*time.Millisecond {
				if !progressAnchorSet {
					fmt.Print("\x1b[s")
					progressAnchorSet = true
				}
				fmt.Printf("\x1b[u\x1b[JScanning: %s", path)
				lastProgressUpdate = now
			}

			if !d.IsDir() {
				return nil
			}

			if strings.EqualFold(d.Name(), targetName) {
				if isLikelyLevelDBDir(path) {
					if _, ok := seen[path]; !ok {
						seen[path] = struct{}{}
						results = append(results, path)
					}
				}
				return filepath.SkipDir
			}

			return nil
		})
		if errors.Is(walkErr, errScanStopped) {
			break
		}
	}

	if progressAnchorSet {
		fmt.Print("\x1b[u\x1b[J")
	}
	fmt.Println()

	return results
}

func windowsRoots() []string {
	if runtime.GOOS == "windows" {
		roots, err := windowsFixedDiskRoots()
		if err == nil {
			return roots
		}
		fmt.Printf("warning: failed to query fixed local disks (%v)\n", err)
		return nil
	}

	var roots []string
	for drive := 'A'; drive <= 'Z'; drive++ {
		root := fmt.Sprintf("%c:\\\\", drive)
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			roots = append(roots, root)
		}
	}
	return roots
}

func windowsFixedDiskRoots() ([]string, error) {
	cmd := exec.Command(
		"powershell",
		"-NoProfile",
		"-Command",
		`Get-CimInstance Win32_LogicalDisk -Filter "DriveType=3" | Select-Object -ExpandProperty DeviceID`,
	)

	output, err := cmd.Output()
	if err != nil {
		return nil, err
	}

	var roots []string
	for _, line := range strings.Split(string(output), "\n") {
		drive := strings.TrimSpace(line)
		if drive == "" {
			continue
		}
		if !strings.HasSuffix(drive, ":") {
			continue
		}
		roots = append(roots, drive+"\\")
	}

	return roots, nil
}

func openDatabase(dbPath string) (*leveldb.DB, string, error) {
	db, err := leveldb.OpenFile(dbPath, nil)
	if err == nil {
		return db, "", nil
	}

	clonedPath, cloneErr := cloneLevelDBDir(dbPath)
	if cloneErr != nil {
		return nil, "", fmt.Errorf("open db failed: %v (clone fallback failed: %v)", err, cloneErr)
	}

	db, openCloneErr := leveldb.OpenFile(clonedPath, nil)
	if openCloneErr != nil {
		_ = os.RemoveAll(filepath.Dir(clonedPath))
		return nil, "", fmt.Errorf("open db failed: %v (snapshot open failed: %v)", err, openCloneErr)
	}

	return db, clonedPath, nil
}

func cloneLevelDBDir(src string) (string, error) {
	tempRoot, err := os.MkdirTemp("", "leveldb-snapshot-")
	if err != nil {
		return "", err
	}

	dst := filepath.Join(tempRoot, "db")
	if err := os.MkdirAll(dst, 0755); err != nil {
		_ = os.RemoveAll(tempRoot)
		return "", err
	}

	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		if rel == "." {
			return nil
		}

		if d.Name() == "LOCK" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		dstPath := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(dstPath, 0755)
		}

		return copyFile(path, dstPath)
	})
	if err != nil {
		_ = os.RemoveAll(tempRoot)
		return "", err
	}

	return dst, nil
}

func copyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}

	_, copyErr := io.Copy(dstFile, srcFile)
	closeErr := dstFile.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func normalizeScriptContent(raw []byte) string {
	text := string(raw)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return text
	}

	// Some stores serialize raw script text as a JSON string.
	if strings.HasPrefix(trimmed, "\"") && strings.HasSuffix(trimmed, "\"") {
		var decoded string
		if err := json.Unmarshal(raw, &decoded); err == nil {
			return decoded
		}
	}

	// Some stores wrap the script in JSON payloads; prefer "code" when present.
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err == nil {
			if code, ok := payload["code"].(string); ok && code != "" {
				return code
			}
		}
	}

	return text
}

func extractScriptName(script string) string {
	scanner := bufio.NewScanner(strings.NewReader(script))
	lineNo := 0
	inHeader := false

	for scanner.Scan() {
		lineNo++
		if lineNo > 250 {
			break
		}

		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		if strings.Contains(line, "==UserScript==") {
			inHeader = true
			continue
		}
		if strings.Contains(line, "==/UserScript==") {
			if inHeader {
				break
			}
			continue
		}

		if !inHeader && !isCommentLine(line) {
			break
		}

		cleaned := stripCommentPrefix(line)
		if name, ok := parseNameTag(cleaned); ok {
			return name
		}
	}

	return "unnamed_script"
}

func isCommentLine(line string) bool {
	return strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") || strings.HasPrefix(line, "*") || strings.HasPrefix(line, "*/")
}

func stripCommentPrefix(line string) string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "//")
	line = strings.TrimPrefix(line, "/*")
	line = strings.TrimPrefix(line, "*/")
	line = strings.TrimPrefix(line, "*")
	return strings.TrimSpace(line)
}

func parseNameTag(line string) (string, bool) {
	if !strings.HasPrefix(line, "@name") {
		return "", false
	}

	rest := strings.TrimSpace(strings.TrimPrefix(line, "@name"))
	if rest == "" || strings.HasPrefix(rest, ":") {
		return "", false
	}

	return rest, true
}

func sanitizeFileName(name string) string {
	if name == "" {
		return "unnamed_script"
	}

	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 32:
			b.WriteRune('_')
		case strings.ContainsRune(`<>:"/\\|?*`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}

	clean := strings.TrimSpace(b.String())
	clean = strings.Join(strings.Fields(clean), " ")
	clean = strings.Trim(clean, ". ")

	if clean == "" {
		clean = "unnamed_script"
	}

	const maxRunes = 120
	runes := []rune(clean)
	if len(runes) > maxRunes {
		clean = string(runes[:maxRunes])
	}

	return clean
}

func nextAvailablePath(dir, base, ext string) (string, error) {
	candidate := filepath.Join(dir, base+ext)
	if _, err := os.Stat(candidate); os.IsNotExist(err) {
		return candidate, nil
	} else if err != nil {
		return "", err
	}

	for i := 1; ; i++ {
		candidate = filepath.Join(dir, base+" ("+strconv.Itoa(i)+")"+ext)
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
}
