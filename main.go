package main

import (
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"github.com/spf13/cobra"
)

//go:embed templates/*
var templateFS embed.FS

// Block represents a time block or note
type Block struct {
	ID           string
	Week         string
	Day          string
	Description  string
	PlannedStart sql.NullString
	PlannedEnd   sql.NullString
	ActualStart  sql.NullString
	ActualEnd    sql.NullString
	IsNote       bool
	IsUnplanned  bool
	IsDone       bool
	Tags         sql.NullString
	CreatedAt    time.Time
}

var db *sql.DB

func main() {
	initDB()
	defer db.Close()

	rootCmd := &cobra.Command{
		Use:   "wk",
		Short: "Week planner - plan your time blocks and track reality",
	}

	// wk add [day] <start>-<end> "<desc>"
	addCmd := &cobra.Command{
		Use:   "add [day] <start>-<end> <description>",
		Short: "Add a planned time block (day defaults to today)",
		Args:  cobra.MinimumNArgs(2),
		Run:   cmdAdd,
	}
	addCmd.Flags().StringP("tag", "t", "", "Tag for the block (or use #hashtag in description)")

	// wk note [day] "<text>"
	noteCmd := &cobra.Command{
		Use:   "note [day] <text>",
		Short: "Add a floating note (day defaults to today)",
		Args:  cobra.MinimumNArgs(1),
		Run:   cmdNote,
	}
	noteCmd.Flags().StringP("tag", "t", "", "Tag for the note (or use #hashtag in text)")

	// wk actual <id> <start>-<end>
	actualCmd := &cobra.Command{
		Use:   "actual <id> <start>-<end>",
		Short: "Record actual time for a block",
		Args:  cobra.MinimumNArgs(2),
		Run:   cmdActual,
	}
	actualCmd.Flags().Bool("unplanned", false, "Record an unplanned block")
	actualCmd.Flags().StringP("tag", "t", "", "Tag for unplanned blocks (or use #hashtag in description)")

	// wk done <id>
	doneCmd := &cobra.Command{
		Use:   "done <id>",
		Short: "Mark a block as done",
		Args:  cobra.ExactArgs(1),
		Run:   cmdDone,
	}

	// wk undone <id>
	undoneCmd := &cobra.Command{
		Use:   "undone <id>",
		Short: "Unmark a block as done",
		Args:  cobra.ExactArgs(1),
		Run:   cmdUndone,
	}

	// wk rm <id>
	rmCmd := &cobra.Command{
		Use:   "rm <id>",
		Short: "Remove a block",
		Args:  cobra.ExactArgs(1),
		Run:   cmdRm,
	}

	// wk ls
	lsCmd := &cobra.Command{
		Use:   "ls [day]",
		Short: "List blocks for current week or specific day",
		Args:  cobra.MaximumNArgs(1),
		Run:   cmdLs,
	}
	lsCmd.Flags().Bool("last", false, "Show last week")
	lsCmd.Flags().Bool("next", false, "Show next week")
	lsCmd.Flags().String("week", "", "Show specific week (e.g., 2025-W06)")
	lsCmd.Flags().String("tag", "", "Filter by tags (comma-separated, e.g., work,urgent)")
	lsCmd.Flags().String("month", "", "Show monthly summary (e.g., 2026-03)")

	// wk serve
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the web viewer",
		Run:   cmdServe,
	}
	serveCmd.Flags().IntP("port", "p", 8080, "Port to listen on")

	rootCmd.AddCommand(addCmd, noteCmd, actualCmd, doneCmd, undoneCmd, rmCmd, lsCmd, serveCmd)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func initDB() {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting home dir: %v\n", err)
		os.Exit(1)
	}

	dbDir := filepath.Join(home, ".wk")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating db dir: %v\n", err)
		os.Exit(1)
	}

	dbPath := filepath.Join(dbDir, "week.db")
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}

	schema := `
	CREATE TABLE IF NOT EXISTS blocks (
		id TEXT PRIMARY KEY,
		week TEXT NOT NULL,
		day TEXT NOT NULL,
		description TEXT NOT NULL,
		planned_start TEXT,
		planned_end TEXT,
		actual_start TEXT,
		actual_end TEXT,
		is_note INTEGER DEFAULT 0,
		is_unplanned INTEGER DEFAULT 0,
		is_done INTEGER DEFAULT 0,
		tags TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_week ON blocks(week);
	CREATE INDEX IF NOT EXISTS idx_week_day ON blocks(week, day);
	`
	if _, err := db.Exec(schema); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating schema: %v\n", err)
		os.Exit(1)
	}

	// Migration: add tags column to existing databases (ignore error if exists)
	db.Exec(`ALTER TABLE blocks ADD COLUMN tags TEXT`)
}

func generateID() string {
	bytes := make([]byte, 3) // 3 bytes = 6 hex chars
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

// parseDay handles: monday, +monday (next week), ~monday (last week), 2025-02-10 (explicit date), today
func parseDay(input string) (week string, day string, err error) {
	input = strings.ToLower(strings.TrimSpace(input))

	days := []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}
	dayMap := make(map[string]int)
	for i, d := range days {
		dayMap[d] = i
	}

	// Handle "today"
	if input == "today" {
		now := time.Now()
		year, isoWeek := now.ISOWeek()
		week = fmt.Sprintf("%d-W%02d", year, isoWeek)
		day = strings.ToLower(now.Weekday().String())
		return week, day, nil
	}

	// Explicit date: 2025-02-10
	if matched, _ := regexp.MatchString(`^\d{4}-\d{2}-\d{2}$`, input); matched {
		t, err := time.Parse("2006-01-02", input)
		if err != nil {
			return "", "", fmt.Errorf("invalid date format: %s", input)
		}
		year, isoWeek := t.ISOWeek()
		week = fmt.Sprintf("%d-W%02d", year, isoWeek)
		day = strings.ToLower(t.Weekday().String())
		if day == "sunday" {
			day = "sunday"
		}
		return week, day, nil
	}

	// Next week: +monday / Last week: ~monday
	nextWeek := false
	lastWeek := false
	if strings.HasPrefix(input, "+") {
		nextWeek = true
		input = input[1:]
	} else if strings.HasPrefix(input, "~") {
		lastWeek = true
		input = input[1:]
	}

	if _, ok := dayMap[input]; !ok {
		return "", "", fmt.Errorf("invalid day: %s", input)
	}

	now := time.Now()
	year, isoWeek := now.ISOWeek()
	if nextWeek {
		isoWeek++
		if isoWeek > 52 {
			year++
			isoWeek = 1
		}
	} else if lastWeek {
		isoWeek--
		if isoWeek < 1 {
			year--
			isoWeek = 52
		}
	}

	return fmt.Sprintf("%d-W%02d", year, isoWeek), input, nil
}

// parseTimeRange parses "14:00-16:00" into start and end
func parseTimeRange(input string) (start string, end string, err error) {
	parts := strings.Split(input, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid time range: %s (expected HH:MM-HH:MM)", input)
	}

	timeRegex := regexp.MustCompile(`^\d{1,2}:\d{2}$`)
	start = strings.TrimSpace(parts[0])
	end = strings.TrimSpace(parts[1])

	if !timeRegex.MatchString(start) || !timeRegex.MatchString(end) {
		return "", "", fmt.Errorf("invalid time format: %s (expected HH:MM-HH:MM)", input)
	}

	// Normalize to HH:MM
	if len(start) == 4 {
		start = "0" + start
	}
	if len(end) == 4 {
		end = "0" + end
	}

	return start, end, nil
}

// isTimeRange checks if a string looks like "HH:MM-HH:MM"
func isTimeRange(s string) bool {
	matched, _ := regexp.MatchString(`^\d{1,2}:\d{2}-\d{1,2}:\d{2}$`, s)
	return matched
}

// isDayArg checks if a string looks like a day argument
func isDayArg(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	days := []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday", "today"}
	for _, d := range days {
		if s == d || s == "+"+d {
			return true
		}
	}
	// Check for explicit date YYYY-MM-DD
	if matched, _ := regexp.MatchString(`^\d{4}-\d{2}-\d{2}$`, s); matched {
		return true
	}
	// Check for +day
	if strings.HasPrefix(s, "+") {
		rest := s[1:]
		for _, d := range days[:7] { // exclude "today" for +today
			if rest == d {
				return true
			}
		}
	}
	return false
}

// extractTags extracts #hashtags from description and returns cleaned desc + tags
func extractTags(desc string, flagTag string) (cleanDesc string, tags string) {
	hashtagRe := regexp.MustCompile(`#(\w+)`)
	matches := hashtagRe.FindAllStringSubmatch(desc, -1)

	var tagList []string

	// Add flag tag first if present
	if flagTag != "" {
		tagList = append(tagList, strings.ToLower(flagTag))
	}

	// Extract hashtags from description
	for _, m := range matches {
		tagList = append(tagList, strings.ToLower(m[1]))
	}

	// Remove hashtags from description
	cleanDesc = strings.TrimSpace(hashtagRe.ReplaceAllString(desc, ""))

	// Dedupe tags
	seen := make(map[string]bool)
	var uniqueTags []string
	for _, t := range tagList {
		if !seen[t] {
			seen[t] = true
			uniqueTags = append(uniqueTags, t)
		}
	}

	if len(uniqueTags) > 0 {
		tags = strings.Join(uniqueTags, ",")
	}
	return cleanDesc, tags
}

// filterBlocksByTags returns only blocks that match at least one of the given filter tags.
func filterBlocksByTags(blocks []Block, filterTags []string) []Block {
	if len(filterTags) == 0 {
		return blocks
	}
	tagSet := make(map[string]bool)
	for _, t := range filterTags {
		t = strings.TrimSpace(strings.ToLower(t))
		if t != "" {
			tagSet[t] = true
		}
	}
	if len(tagSet) == 0 {
		return blocks
	}
	var filtered []Block
	for _, b := range blocks {
		if !b.Tags.Valid || b.Tags.String == "" {
			continue
		}
		for _, bt := range strings.Split(b.Tags.String, ",") {
			if tagSet[strings.TrimSpace(bt)] {
				filtered = append(filtered, b)
				break
			}
		}
	}
	return filtered
}

// parseTags splits a comma-separated tag string into a slice, trimming and lowering each.
func parseTags(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	var tags []string
	for _, p := range parts {
		p = strings.TrimSpace(strings.ToLower(p))
		if p != "" {
			tags = append(tags, p)
		}
	}
	return tags
}

func cmdAdd(cmd *cobra.Command, args []string) {
	var dayArg, timeArg string
	var descArgs []string

	// Detect if first arg is a time range (day omitted, defaults to today)
	if isTimeRange(args[0]) {
		dayArg = "today"
		timeArg = args[0]
		descArgs = args[1:]
	} else {
		dayArg = args[0]
		timeArg = args[1]
		descArgs = args[2:]
	}

	week, day, err := parseDay(dayArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	start, end, err := parseTimeRange(timeArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	flagTag, _ := cmd.Flags().GetString("tag")
	rawDesc := strings.Join(descArgs, " ")
	desc, tags := extractTags(rawDesc, flagTag)

	id := generateID()

	_, err = db.Exec(`
		INSERT INTO blocks (id, week, day, description, planned_start, planned_end, tags)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, id, week, day, desc, start, end, tags)

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error adding block: %v\n", err)
		os.Exit(1)
	}

	tagStr := ""
	if tags != "" {
		tagStr = fmt.Sprintf(" [%s]", tags)
	}
	fmt.Printf("[%s] Added: %s %s-%s %s%s\n", id, day, start, end, desc, tagStr)
}

func cmdNote(cmd *cobra.Command, args []string) {
	var dayArg string
	var descArgs []string

	// Check if first arg looks like a day
	if isDayArg(args[0]) {
		dayArg = args[0]
		descArgs = args[1:]
	} else {
		dayArg = "today"
		descArgs = args
	}

	if len(descArgs) == 0 {
		fmt.Fprintf(os.Stderr, "Error: note text required\n")
		os.Exit(1)
	}

	week, day, err := parseDay(dayArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	flagTag, _ := cmd.Flags().GetString("tag")
	rawDesc := strings.Join(descArgs, " ")
	desc, tags := extractTags(rawDesc, flagTag)

	id := generateID()

	_, err = db.Exec(`
		INSERT INTO blocks (id, week, day, description, is_note, tags)
		VALUES (?, ?, ?, ?, 1, ?)
	`, id, week, day, desc, tags)

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error adding note: %v\n", err)
		os.Exit(1)
	}

	tagStr := ""
	if tags != "" {
		tagStr = fmt.Sprintf(" [%s]", tags)
	}
	fmt.Printf("[%s] Note added to %s: %s%s\n", id, day, desc, tagStr)
}

func cmdActual(cmd *cobra.Command, args []string) {
	unplanned, _ := cmd.Flags().GetBool("unplanned")

	if unplanned {
		// wk actual --unplanned [day] <start>-<end> "<desc>"
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "Usage: wk actual --unplanned [day] <start>-<end> <description>\n")
			os.Exit(1)
		}

		var dayArg, timeArg string
		var descArgs []string

		// Detect if first arg is a time range (day omitted, defaults to today)
		if isTimeRange(args[0]) {
			dayArg = "today"
			timeArg = args[0]
			descArgs = args[1:]
		} else {
			dayArg = args[0]
			timeArg = args[1]
			descArgs = args[2:]
		}

		week, day, err := parseDay(dayArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		start, end, err := parseTimeRange(timeArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		if len(descArgs) == 0 {
			fmt.Fprintf(os.Stderr, "Error: description required\n")
			os.Exit(1)
		}

		flagTag, _ := cmd.Flags().GetString("tag")
		rawDesc := strings.Join(descArgs, " ")
		desc, tags := extractTags(rawDesc, flagTag)

		id := generateID()

		_, err = db.Exec(`
			INSERT INTO blocks (id, week, day, description, actual_start, actual_end, is_unplanned, is_done, tags)
			VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?)
		`, id, week, day, desc, start, end, tags)

		if err != nil {
			fmt.Fprintf(os.Stderr, "Error adding unplanned block: %v\n", err)
			os.Exit(1)
		}

		tagStr := ""
		if tags != "" {
			tagStr = fmt.Sprintf(" [%s]", tags)
		}
		fmt.Printf("[%s] ⚡ Unplanned: %s %s-%s %s%s\n", id, day, start, end, desc, tagStr)
		return
	}

	// wk actual <id> <start>-<end>
	if len(args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: wk actual <id> <start>-<end>\n")
		os.Exit(1)
	}

	id := args[0]
	start, end, err := parseTimeRange(args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	result, err := db.Exec(`
		UPDATE blocks SET actual_start = ?, actual_end = ? WHERE id = ?
	`, start, end, id)

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error updating block: %v\n", err)
		os.Exit(1)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		fmt.Fprintf(os.Stderr, "Block not found: %s\n", id)
		os.Exit(1)
	}

	fmt.Printf("[%s] Actual time recorded: %s-%s\n", id, start, end)
}

func cmdDone(cmd *cobra.Command, args []string) {
	result, err := db.Exec(`UPDATE blocks SET is_done = 1 WHERE id = ?`, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		fmt.Fprintf(os.Stderr, "Block not found: %s\n", args[0])
		os.Exit(1)
	}
	fmt.Printf("[%s] ✓ Marked done\n", args[0])
}

func cmdUndone(cmd *cobra.Command, args []string) {
	result, err := db.Exec(`UPDATE blocks SET is_done = 0 WHERE id = ?`, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		fmt.Fprintf(os.Stderr, "Block not found: %s\n", args[0])
		os.Exit(1)
	}
	fmt.Printf("[%s] Unmarked done\n", args[0])
}

func cmdRm(cmd *cobra.Command, args []string) {
	result, err := db.Exec(`DELETE FROM blocks WHERE id = ?`, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		fmt.Fprintf(os.Stderr, "Block not found: %s\n", args[0])
		os.Exit(1)
	}
	fmt.Printf("[%s] Deleted\n", args[0])
}

func getWeek(cmd *cobra.Command) string {
	if w, _ := cmd.Flags().GetString("week"); w != "" {
		return w
	}

	now := time.Now()
	year, isoWeek := now.ISOWeek()

	if last, _ := cmd.Flags().GetBool("last"); last {
		isoWeek--
		if isoWeek < 1 {
			year--
			isoWeek = 52
		}
	} else if next, _ := cmd.Flags().GetBool("next"); next {
		isoWeek++
		if isoWeek > 52 {
			year++
			isoWeek = 1
		}
	}

	return fmt.Sprintf("%d-W%02d", year, isoWeek)
}

func weekDateRange(week string) string {
	// Parse 2025-W06 and return "Feb 3 - Feb 9"
	var year, weekNum int
	fmt.Sscanf(week, "%d-W%d", &year, &weekNum)

	// Find the Monday of that ISO week
	jan1 := time.Date(year, 1, 1, 0, 0, 0, 0, time.Local)
	daysToMonday := int(time.Monday - jan1.Weekday())
	if daysToMonday > 0 {
		daysToMonday -= 7
	}
	firstMonday := jan1.AddDate(0, 0, daysToMonday)
	monday := firstMonday.AddDate(0, 0, (weekNum-1)*7)
	sunday := monday.AddDate(0, 0, 6)

	return fmt.Sprintf("%s - %s", monday.Format("Jan 2"), sunday.Format("Jan 2"))
}

func dayDate(week, day string) string {
	var year, weekNum int
	fmt.Sscanf(week, "%d-W%d", &year, &weekNum)

	jan1 := time.Date(year, 1, 1, 0, 0, 0, 0, time.Local)
	daysToMonday := int(time.Monday - jan1.Weekday())
	if daysToMonday > 0 {
		daysToMonday -= 7
	}
	firstMonday := jan1.AddDate(0, 0, daysToMonday)
	monday := firstMonday.AddDate(0, 0, (weekNum-1)*7)

	dayOffsets := map[string]int{
		"monday": 0, "tuesday": 1, "wednesday": 2, "thursday": 3,
		"friday": 4, "saturday": 5, "sunday": 6,
	}
	targetDate := monday.AddDate(0, 0, dayOffsets[day])
	return targetDate.Format("Jan 2")
}

// dayToDate reconstructs a time.Time from an ISO week string and day name.
func dayToDate(week, day string) time.Time {
	var year, weekNum int
	fmt.Sscanf(week, "%d-W%d", &year, &weekNum)

	jan1 := time.Date(year, 1, 1, 0, 0, 0, 0, time.Local)
	daysToMonday := int(time.Monday - jan1.Weekday())
	if daysToMonday > 0 {
		daysToMonday -= 7
	}
	firstMonday := jan1.AddDate(0, 0, daysToMonday)
	monday := firstMonday.AddDate(0, 0, (weekNum-1)*7)

	dayOffsets := map[string]int{
		"monday": 0, "tuesday": 1, "wednesday": 2, "thursday": 3,
		"friday": 4, "saturday": 5, "sunday": 6,
	}
	return monday.AddDate(0, 0, dayOffsets[day])
}

// blockHours calculates the duration in hours for a block.
// Uses actual times if available, otherwise planned times. Returns 0 for notes.
func blockHours(b Block) float64 {
	if b.IsNote {
		return 0
	}

	var startStr, endStr string
	if b.ActualStart.Valid && b.ActualEnd.Valid {
		startStr = b.ActualStart.String
		endStr = b.ActualEnd.String
	} else if b.PlannedStart.Valid && b.PlannedEnd.Valid {
		startStr = b.PlannedStart.String
		endStr = b.PlannedEnd.String
	} else {
		return 0
	}

	parse := func(s string) int {
		var h, m int
		fmt.Sscanf(s, "%d:%d", &h, &m)
		return h*60 + m
	}

	startMin := parse(startStr)
	endMin := parse(endStr)
	diff := endMin - startMin
	if diff < 0 {
		diff += 24 * 60 // handle crossing midnight
	}
	return float64(diff) / 60 // ponytail: round only at display, per-block rounding inflated 15-min slots
}

// getMonthWeeks returns all ISO week strings that overlap with the given month.
func getMonthWeeks(year int, month time.Month) []string {
	first := time.Date(year, month, 1, 0, 0, 0, 0, time.Local)
	last := first.AddDate(0, 1, -1)

	seen := make(map[string]bool)
	var weeks []string
	for d := first; !d.After(last); d = d.AddDate(0, 0, 1) {
		y, w := d.ISOWeek()
		wk := fmt.Sprintf("%d-W%02d", y, w)
		if !seen[wk] {
			seen[wk] = true
			weeks = append(weeks, wk)
		}
	}
	return weeks
}

type monthDay struct {
	date        time.Time
	week        string
	hours       float64
	descriptions []string
}

func cmdLsMonth(monthStr string, filterTags []string) {
	// Parse "2026-03" → year, month
	var year, monthNum int
	if _, err := fmt.Sscanf(monthStr, "%d-%d", &year, &monthNum); err != nil || monthNum < 1 || monthNum > 12 {
		fmt.Fprintf(os.Stderr, "Error: invalid month format: %s (expected YYYY-MM)\n", monthStr)
		os.Exit(1)
	}
	month := time.Month(monthNum)

	weeks := getMonthWeeks(year, month)

	// Collect all blocks for the month
	dayMap := make(map[string]*monthDay) // keyed by "2026-03-07"

	for _, week := range weeks {
		rows, err := db.Query(`
			SELECT id, week, day, description, planned_start, planned_end, actual_start, actual_end, is_note, is_unplanned, is_done, tags
			FROM blocks WHERE week = ?
			ORDER BY
				CASE WHEN planned_start IS NOT NULL THEN planned_start
				     WHEN actual_start IS NOT NULL THEN actual_start
				     ELSE '99:99' END,
				created_at
		`, week)
		if err != nil {
			continue
		}

		for rows.Next() {
			var b Block
			rows.Scan(&b.ID, &b.Week, &b.Day, &b.Description, &b.PlannedStart, &b.PlannedEnd,
				&b.ActualStart, &b.ActualEnd, &b.IsNote, &b.IsUnplanned, &b.IsDone, &b.Tags)

			// Filter by tags
			filtered := filterBlocksByTags([]Block{b}, filterTags)
			if len(filtered) == 0 {
				continue
			}

			d := dayToDate(week, b.Day)
			if d.Month() != month || d.Year() != year {
				continue
			}

			key := d.Format("2006-01-02")
			if _, ok := dayMap[key]; !ok {
				dayMap[key] = &monthDay{date: d, week: week}
			}

			h := blockHours(b)
			dayMap[key].hours += h

			if !b.IsNote && h > 0 {
				desc := b.Description
				if b.Tags.Valid && b.Tags.String != "" {
					desc += " #" + strings.ReplaceAll(b.Tags.String, ",", " #")
				}
				// Avoid duplicate descriptions on same day
				found := false
				for _, existing := range dayMap[key].descriptions {
					if existing == desc {
						found = true
						break
					}
				}
				if !found {
					dayMap[key].descriptions = append(dayMap[key].descriptions, desc)
				}
			}
		}
		rows.Close()
	}

	// Sort dates
	var dates []string
	for k := range dayMap {
		dates = append(dates, k)
	}
	sort.Strings(dates)

	if len(dates) == 0 {
		fmt.Printf("\n%s %d\n", month.String(), year)
		fmt.Println(strings.Repeat("─", 66))
		fmt.Println("\n  No entries found.\n")
		return
	}

	// Render
	fmt.Printf("\n%s %d\n", month.String(), year)
	if len(filterTags) > 0 {
		fmt.Printf("Filtering by tags: #%s\n", strings.Join(filterTags, " #"))
	}
	fmt.Println(strings.Repeat("─", 66))
	fmt.Printf("\n  %-13s%-7s%6s  %s\n", "Date", "Day", "Hours", "Description")
	fmt.Printf("  %s\n", strings.Repeat("─", 63))

	var grandTotal float64
	currentWeek := ""
	weekTotal := 0.0

	for i, key := range dates {
		md := dayMap[key]

		// Week subtotal when week changes
		if currentWeek != "" && md.week != currentWeek {
			fmt.Printf("  %20s%s\n", "", "─────")
			fmt.Printf("  %-13s%-7s%5.1f\n", weekShort(currentWeek)+" subtotal", "", weekTotal)
			fmt.Println()
			weekTotal = 0
		}
		currentWeek = md.week

		dayName := md.date.Format("Mon")
		dateStr := md.date.Format("Jan 2")
		desc := strings.Join(md.descriptions, "; ")

		hours := math.Round(md.hours*10) / 10
		weekTotal += md.hours
		grandTotal += md.hours

		fmt.Printf("  %-13s%-7s%5.1f  %s\n", dateStr, dayName, hours, desc)

		// Last entry — print final week subtotal
		if i == len(dates)-1 {
			fmt.Printf("  %20s%s\n", "", "─────")
			fmt.Printf("  %-13s%-7s%5.1f\n", weekShort(currentWeek)+" subtotal", "", weekTotal)
		}
	}

	fmt.Printf("\n  %s\n", strings.Repeat("═", 63))
	fmt.Printf("  %-13s%-7s%5.1f\n\n", "TOTAL", "", grandTotal)
}

func weekShort(week string) string {
	var year, weekNum int
	fmt.Sscanf(week, "%d-W%d", &year, &weekNum)
	return fmt.Sprintf("W%d", weekNum)
}

func cmdLs(cmd *cobra.Command, args []string) {
	// Month view
	if monthStr, _ := cmd.Flags().GetString("month"); monthStr != "" {
		tagFlag, _ := cmd.Flags().GetString("tag")
		filterTags := parseTags(tagFlag)
		cmdLsMonth(monthStr, filterTags)
		return
	}

	week := getWeek(cmd)
	days := []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

	var filterDay string
	if len(args) > 0 {
		_, parsedDay, err := parseDay(args[0])
		if err == nil {
			filterDay = parsedDay
		} else {
			filterDay = strings.ToLower(args[0])
		}
	}

	tagFlag, _ := cmd.Flags().GetString("tag")
	filterTags := parseTags(tagFlag)

	fmt.Printf("\nWeek %s (%s)\n", week, weekDateRange(week))
	if len(filterTags) > 0 {
		fmt.Printf("Filtering by tags: #%s\n", strings.Join(filterTags, " #"))
	}
	fmt.Println(strings.Repeat("─", 50))

	for _, day := range days {
		if filterDay != "" && filterDay != day {
			continue
		}

		rows, err := db.Query(`
			SELECT id, description, planned_start, planned_end, actual_start, actual_end, is_note, is_unplanned, is_done, tags
			FROM blocks WHERE week = ? AND day = ?
			ORDER BY 
				CASE WHEN planned_start IS NOT NULL THEN planned_start 
				     WHEN actual_start IS NOT NULL THEN actual_start 
				     ELSE '99:99' END,
				created_at
		`, week, day)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error querying: %v\n", err)
			continue
		}

		var blocks []Block
		for rows.Next() {
			var b Block
			rows.Scan(&b.ID, &b.Description, &b.PlannedStart, &b.PlannedEnd,
				&b.ActualStart, &b.ActualEnd, &b.IsNote, &b.IsUnplanned, &b.IsDone, &b.Tags)
			blocks = append(blocks, b)
		}
		rows.Close()

		blocks = filterBlocksByTags(blocks, filterTags)

		if len(blocks) == 0 && filterDay == "" {
			continue
		}

		fmt.Printf("\n%s (%s)\n", strings.ToUpper(day), dayDate(week, day))

		for _, b := range blocks {
			tagStr := ""
			if b.Tags.Valid && b.Tags.String != "" {
				tagStr = fmt.Sprintf(" #%s", strings.ReplaceAll(b.Tags.String, ",", " #"))
			}

			if b.IsNote {
				fmt.Printf("  • %s%s\n", b.Description, tagStr)
				continue
			}

			status := "   " // 3 spaces (no symbol)
			if b.IsDone {
				status = "✓  " // checkmark (1 col) + 2 spaces = 3 cols
			}
			if b.IsUnplanned {
				status = "⚡ " // emoji (2 cols) + 1 space = 3 cols
			}

			timeStr := ""
			timeWidth := 25 // max: "HH:MM-HH:MM → HH:MM-HH:MM"
			if b.IsUnplanned {
				timeStr = fmt.Sprintf("%s-%s", b.ActualStart.String, b.ActualEnd.String)
			} else if b.ActualStart.Valid {
				timeStr = fmt.Sprintf("%s-%s → %s-%s",
					b.PlannedStart.String, b.PlannedEnd.String,
					b.ActualStart.String, b.ActualEnd.String)
			} else {
				timeStr = fmt.Sprintf("%s-%s", b.PlannedStart.String, b.PlannedEnd.String)
			}
			// Pad based on rune count (display width), not byte count
			padding := timeWidth - len([]rune(timeStr))
			if padding > 0 {
				timeStr += strings.Repeat(" ", padding)
			}

			fmt.Printf("  [%s] %s%s %s%s\n", b.ID, status, timeStr, b.Description, tagStr)
		}
	}
	fmt.Println()
}

func cmdServe(cmd *cobra.Command, args []string) {
	port, _ := cmd.Flags().GetInt("port")

	funcMap := template.FuncMap{
		"splitTags": func(s string) []string {
			if s == "" {
				return nil
			}
			return strings.Split(s, ",")
		},
		"joinTags": func(tags []string) string {
			return strings.Join(tags, ",")
		},
	}
	tmpl, err := template.New("").Funcs(funcMap).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing templates: %v\n", err)
		os.Exit(1)
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		week := r.URL.Query().Get("week")
		if week == "" {
			year, isoWeek := time.Now().ISOWeek()
			week = fmt.Sprintf("%d-W%02d", year, isoWeek)
		}

		filterTags := parseTags(r.URL.Query().Get("tags"))

		days := []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}
		data := struct {
			Week       string
			DateRange  string
			Days       []DayData
			PrevWeek   string
			NextWeek   string
			FilterTags []string
		}{
			Week:       week,
			DateRange:  weekDateRange(week),
			Days:       make([]DayData, 0),
			FilterTags: filterTags,
		}

		// Calculate prev/next weeks
		var year, weekNum int
		fmt.Sscanf(week, "%d-W%d", &year, &weekNum)
		prevWeek := weekNum - 1
		prevYear := year
		if prevWeek < 1 {
			prevYear--
			prevWeek = 52
		}
		nextWeek := weekNum + 1
		nextYear := year
		if nextWeek > 52 {
			nextYear++
			nextWeek = 1
		}
		data.PrevWeek = fmt.Sprintf("%d-W%02d", prevYear, prevWeek)
		data.NextWeek = fmt.Sprintf("%d-W%02d", nextYear, nextWeek)

		for _, day := range days {
			dayData := DayData{Name: strings.Title(day)}

			rows, _ := db.Query(`
				SELECT id, description, planned_start, planned_end, actual_start, actual_end, is_note, is_unplanned, is_done, tags
				FROM blocks WHERE week = ? AND day = ?
				ORDER BY
					CASE WHEN planned_start IS NOT NULL THEN planned_start
					     WHEN actual_start IS NOT NULL THEN actual_start
					     ELSE '99:99' END,
					created_at
			`, week, day)

			var blocks []Block
			for rows.Next() {
				var b Block
				rows.Scan(&b.ID, &b.Description, &b.PlannedStart, &b.PlannedEnd,
					&b.ActualStart, &b.ActualEnd, &b.IsNote, &b.IsUnplanned, &b.IsDone, &b.Tags)
				blocks = append(blocks, b)
			}
			rows.Close()

			dayData.Blocks = filterBlocksByTags(blocks, filterTags)
			data.Days = append(data.Days, dayData)
		}

		tmpl.ExecuteTemplate(w, "index.html", data)
	})

	http.HandleFunc("/month", func(w http.ResponseWriter, r *http.Request) {
		monthParam := r.URL.Query().Get("month")
		if monthParam == "" {
			now := time.Now()
			monthParam = fmt.Sprintf("%d-%02d", now.Year(), now.Month())
		}

		var year, monthNum int
		if _, err := fmt.Sscanf(monthParam, "%d-%d", &year, &monthNum); err != nil || monthNum < 1 || monthNum > 12 {
			http.Error(w, "Invalid month format (expected YYYY-MM)", http.StatusBadRequest)
			return
		}
		month := time.Month(monthNum)

		filterTags := parseTags(r.URL.Query().Get("tags"))
		weeks := getMonthWeeks(year, month)

		// Collect blocks grouped by date
		type dayEntry struct {
			date         time.Time
			week         string
			hours        float64
			descriptions []string
		}
		dayMap := make(map[string]*dayEntry)

		for _, week := range weeks {
			rows, err := db.Query(`
				SELECT id, week, day, description, planned_start, planned_end, actual_start, actual_end, is_note, is_unplanned, is_done, tags
				FROM blocks WHERE week = ?
				ORDER BY
					CASE WHEN planned_start IS NOT NULL THEN planned_start
					     WHEN actual_start IS NOT NULL THEN actual_start
					     ELSE '99:99' END,
					created_at
			`, week)
			if err != nil {
				continue
			}

			for rows.Next() {
				var b Block
				rows.Scan(&b.ID, &b.Week, &b.Day, &b.Description, &b.PlannedStart, &b.PlannedEnd,
					&b.ActualStart, &b.ActualEnd, &b.IsNote, &b.IsUnplanned, &b.IsDone, &b.Tags)

				filtered := filterBlocksByTags([]Block{b}, filterTags)
				if len(filtered) == 0 {
					continue
				}

				d := dayToDate(week, b.Day)
				if d.Month() != month || d.Year() != year {
					continue
				}

				key := d.Format("2006-01-02")
				if _, ok := dayMap[key]; !ok {
					dayMap[key] = &dayEntry{date: d, week: week}
				}

				h := blockHours(b)
				dayMap[key].hours += h

				if !b.IsNote && h > 0 {
					desc := b.Description
					if b.Tags.Valid && b.Tags.String != "" {
						tagParts := strings.Split(b.Tags.String, ",")
						for _, t := range tagParts {
							desc += " <a class=\"tag-link\" onclick=\"addTag('" + template.HTMLEscapeString(strings.TrimSpace(t)) + "')\">#" + template.HTMLEscapeString(strings.TrimSpace(t)) + "</a>"
						}
					}
					found := false
					for _, existing := range dayMap[key].descriptions {
						if existing == desc {
							found = true
							break
						}
					}
					if !found {
						dayMap[key].descriptions = append(dayMap[key].descriptions, desc)
					}
				}
			}
			rows.Close()
		}

		// Sort dates
		var dates []string
		for k := range dayMap {
			dates = append(dates, k)
		}
		sort.Strings(dates)

		// Build table rows
		var tableRows []MonthRow
		currentWeek := ""
		weekTotal := 0.0
		var grandTotal float64

		for i, key := range dates {
			de := dayMap[key]

			if currentWeek != "" && de.week != currentWeek {
				tableRows = append(tableRows, MonthRow{
					Type:  "subtotal",
					Hours: fmt.Sprintf("%.1f", weekTotal),
					Label: weekShort(currentWeek) + " subtotal",
				})
				weekTotal = 0
			}
			currentWeek = de.week

			hours := math.Round(de.hours*10) / 10
			weekTotal += de.hours
			grandTotal += de.hours

			descHTML := template.HTML(strings.Join(de.descriptions, "; "))
			tableRows = append(tableRows, MonthRow{
				Type:     "day",
				Date:     de.date.Format("Jan 2"),
				DayName:  de.date.Format("Mon"),
				Hours:    fmt.Sprintf("%.1f", hours),
				DescHTML: descHTML,
			})

			if i == len(dates)-1 {
				tableRows = append(tableRows, MonthRow{
					Type:  "subtotal",
					Hours: fmt.Sprintf("%.1f", weekTotal),
					Label: weekShort(currentWeek) + " subtotal",
				})
			}
		}

		tableRows = append(tableRows, MonthRow{
			Type:  "total",
			Hours: fmt.Sprintf("%.1f", grandTotal),
		})

		// Prev/next month
		prevMonth := time.Date(year, month-1, 1, 0, 0, 0, 0, time.Local)
		nextMonth := time.Date(year, month+1, 1, 0, 0, 0, 0, time.Local)

		data := struct {
			MonthName  string
			MonthParam string
			Year       int
			Rows       []MonthRow
			PrevMonth  string
			NextMonth  string
			FilterTags []string
		}{
			MonthName:  month.String(),
			MonthParam: monthParam,
			Year:       year,
			Rows:       tableRows,
			PrevMonth:  fmt.Sprintf("%d-%02d", prevMonth.Year(), prevMonth.Month()),
			NextMonth:  fmt.Sprintf("%d-%02d", nextMonth.Year(), nextMonth.Month()),
			FilterTags: filterTags,
		}

		tmpl.ExecuteTemplate(w, "month.html", data)
	})

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	fmt.Printf("🗓️  Week viewer running at http://%s\n", addr)
	fmt.Println("Press Ctrl+C to stop")

	if err := http.ListenAndServe(addr, nil); err != nil {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
		os.Exit(1)
	}
}

type DayData struct {
	Name   string
	Blocks []Block
}

// MonthRow represents a row in the month HTML table (day, subtotal, or total).
type MonthRow struct {
	Type    string // "day", "subtotal", "total"
	Date    string
	DayName string
	Hours   string
	DescHTML template.HTML
	Label   string
}
