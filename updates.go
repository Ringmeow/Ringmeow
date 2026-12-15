package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"syscall"
	"time"
)

const latestReleaseURL = "https://api.github.com/repos/WhatsSIP/WhatsSIP/releases/latest"

var releaseVersion = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:-([0-9]+))?$`)

func versionNumbers(version string) ([4]uint64, bool) {
	var numbers [4]uint64
	match := releaseVersion.FindStringSubmatch(version)
	if match == nil {
		return numbers, false
	}
	for i := range numbers {
		if match[i+1] == "" {
			continue
		}
		value, err := strconv.ParseUint(match[i+1], 10, 64)
		if err != nil {
			return numbers, false
		}
		numbers[i] = value
	}
	return numbers, true
}

func dashboardUpdateStatus(ctx context.Context, installed string) (message, availableTag string, err error) {
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestReleaseURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}
	var release struct {
		Tag string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release); err != nil {
		return "", "", err
	}
	current, currentOK := versionNumbers(installed)
	latest, latestOK := versionNumbers(release.Tag)
	if !currentOK || !latestOK {
		return "", "", errors.New("unexpected Ringmeow version format")
	}
	for i, number := range current {
		if latest[i] > number {
			return fmt.Sprintf("Ring ring! A new Ringmeow update is calling! Installed version %s. Latest release %s.", installed, release.Tag), release.Tag, nil
		}
		if latest[i] < number {
			return fmt.Sprintf("This build is newer than the latest public release %s.", release.Tag), "", nil
		}
	}
	return fmt.Sprintf("All caught up! Installed version %s matches the latest release %s.", installed, release.Tag), "", nil
}

const updateSchedulePath = "/var/lib/whatssip-update-settings/schedule.json"
const manualUpdatePath = "/var/lib/whatssip-update-settings/manual-update.json"
const defaultUpdateTime = "03:00"

func validUpdateTime(at string) bool {
	_, err := time.Parse("15:04", at)
	return len(at) == 5 && err == nil
}

func savedUpdateSchedule() (bool, string) {
	at := defaultUpdateTime
	file, err := os.OpenFile(updateSchedulePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, at
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 32 {
		return false, at
	}
	var saved string
	if err := json.NewDecoder(io.LimitReader(file, 32)).Decode(&saved); err != nil || !validUpdateTime(saved) {
		return false, at
	}
	return true, saved
}

func saveUpdateSchedule(enabled bool, at string) error {
	if enabled {
		return saveAdminFile(updateSchedulePath, at)
	}
	err := os.Remove(updateSchedulePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
