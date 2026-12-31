package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"ytdm/storage"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-db" {
		// An explicit database path is relative to where the command is run.
		if !strings.Contains(strings.Join(os.Args[2:], " "), "-sqlite-path") {
			useBinaryDir()
		}
		if err := runMigrateDB(os.Args[2:], os.Getenv, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "migrate-db: %v\n", err)
			os.Exit(1)
		}
		return
	}

	logBuffer := NewLogBuffer(100)
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.SetOutput(io.MultiWriter(os.Stdout, logBuffer))
	log.Println("Starting YouTube Media Downloader")
	log.Printf("App commit: %s", getAppCommit())

	useBinaryDir()
	if dir, err := os.Getwd(); err == nil {
		log.Printf("Working directory: %s", dir)
	}

	// Load configuration
	config, err := LoadConfig("data/config.json")
	if err != nil {
		log.Printf("Failed to load config: %v, using defaults", err)
		config = DefaultConfig()
		if err := config.Save("data/config.json"); err != nil {
			log.Printf("Failed to save default config: %v", err)
		}
	}
	logBuffer.SetMaxEntries(config.MaxLogEntries)
	log.Printf("Configuration loaded: %+v", config)

	// Initialize storage. SQLite is the default; Postgres is used when configured and
	// reachable, otherwise ytdm falls back to SQLite rather than refusing to start.
	dbConfig := dbSettingsFromEnv(os.Getenv)
	store, err := openStorage(&dbConfig, log.Printf)
	if err != nil {
		log.Fatalf("Failed to initialize storage: %v", err)
	}
	defer store.Close()
	if dbConfig.Warning != "" {
		log.Printf("WARNING: %s", dbConfig.Warning)
	}
	if dbConfig.Notice != "" {
		log.Printf("Note: %s", dbConfig.Notice)
	}
	dbManager.set(dbConfig)
	log.Printf("Storage initialized: %s", dbConfig.describe(dbConfig.Dialect))

	// Create downloader for migrations
	downloader := NewDownloader(config)

	// Run channel ID migration for any older entries
	migratedCount, migrationErrors := migrateChannelIDs(store, downloader)
	if migratedCount > 0 {
		log.Printf("Completed channel ID migration: %d channel(s) updated", migratedCount)
		if len(migrationErrors) > 0 {
			log.Printf("Migration completed with %d error(s)", len(migrationErrors))
			for _, errMsg := range migrationErrors {
				log.Printf("  - %s", errMsg)
			}
		}
	}

	unknownMigratedVideos, unknownMovedFiles, unknownMigrationErrors := downloader.MigrateUnknownVideos()
	if unknownMigratedVideos > 0 {
		log.Printf("Migrated %d video(s) from unknown folder (%d file(s) moved)", unknownMigratedVideos, unknownMovedFiles)
	}
	if len(unknownMigrationErrors) > 0 {
		log.Printf("Unknown-folder migration completed with %d warning(s)", len(unknownMigrationErrors))
		for _, errMsg := range unknownMigrationErrors {
			log.Printf("  - %s", errMsg)
		}
	}

	startupPrune := RunStartupChannelPruneScan(config, store)
	if startupPrune.VideosPruned > 0 || startupPrune.FilesRemoved > 0 || startupPrune.FilesMoved > 0 {
		log.Printf("Startup prune scan complete: removed %d tracked video(s), %d file(s), moved %d no-prune file(s)", startupPrune.VideosPruned, startupPrune.FilesRemoved, startupPrune.FilesMoved)
	} else {
		log.Println("Startup prune scan complete: no stale tracked channel files found")
	}
	if len(startupPrune.Warnings) > 0 {
		log.Printf("Startup prune scan had %d warning(s)", len(startupPrune.Warnings))
		for _, warning := range startupPrune.Warnings {
			log.Printf("  - %s", warning)
		}
	}

	if migratedToPruned := MigrateExpiredDownloadsToPruned(config, store); migratedToPruned > 0 {
		log.Printf("Migrated %d expired downloaded video(s) to pruned list (preventing re-download)", migratedToPruned)
	}

	if fixed := RepairNFOThumbPaths(config); fixed > 0 {
		log.Printf("Updated the thumbnail path in %d NFO file(s)", fixed)
	}

	// Create the download directory up front so /health can check it before the first
	// download (yt-dlp would otherwise create it lazily).
	if err := os.MkdirAll(config.DownloadDir, 0755); err != nil {
		log.Printf("WARNING: could not create download directory %s: %v", config.DownloadDir, err)
	}

	// Create context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Wait group for goroutines
	var wg sync.WaitGroup

	// Start the updater
	wg.Add(1)
	go func() {
		defer wg.Done()
		RunUpdater(ctx, config)
	}()
	log.Println("yt-dlp updater started")

	// Start the scheduler
	wg.Add(1)
	go func() {
		defer wg.Done()
		RunScheduler(ctx, config, store)
	}()
	log.Println("Scheduler started")

	// Start importing files found in channel folders
	wg.Add(1)
	go func() {
		defer wg.Done()
		RunImporter(ctx, config, store)
	}()

	// Start the API server
	wg.Add(1)
	go func() {
		defer wg.Done()
		StartAPIServer(ctx, config, store, logBuffer)
	}()
	log.Printf("API server started on port %d", config.APIPort)

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	<-sigChan
	log.Println("Shutdown signal received, stopping gracefully...")
	log.Println("Note: In-progress video downloads will complete before shutdown")

	// Cancel context to stop goroutines
	cancel()

	// Wait for goroutines to finish with timeout
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Println("All goroutines stopped")
	case <-time.After(5 * time.Minute):
		log.Println("Shutdown timeout (5 minutes), forcing exit")
	}

	log.Println("YouTube Media Downloader stopped")
}

// migrateChannelIDs resolves and updates YouTube channel IDs for any channels that don't have
// proper UC... canonical IDs. This orchestration lives in package main (rather than as a
// storage.Storage method) because it needs *Downloader, which the storage package cannot
// import back from.
func migrateChannelIDs(store *storage.Storage, downloader *Downloader) (migratedCount int, errors []string) {
	var toMigrate []storage.Channel
	for _, ch := range store.GetChannels() {
		link, ok := ch.Link(siteYouTube)
		if ok && !strings.HasPrefix(link.ID, "UC") {
			ch.ID, ch.URL = link.ID, link.URL
			toMigrate = append(toMigrate, ch)
		}
	}
	if len(toMigrate) == 0 {
		return 0, nil
	}

	log.Printf("Found %d channel(s) needing ID migration", len(toMigrate))

	for _, channel := range toMigrate {
		newID, err := downloader.ResolveChannelID(channel.URL)
		if err != nil {
			errMsg := fmt.Sprintf("Failed to resolve channel ID for %s (%s): %v", channel.Name, channel.URL, err)
			log.Printf("Migration error: %s", errMsg)
			errors = append(errors, errMsg)
			continue
		}

		if err := store.UpdateChannelID(channel.ID, newID); err != nil {
			errMsg := fmt.Sprintf("Failed to update channel ID for %s: %v", channel.Name, err)
			log.Printf("Migration error: %s", errMsg)
			errors = append(errors, errMsg)
			continue
		}
		migratedCount++
	}

	return migratedCount, errors
}
