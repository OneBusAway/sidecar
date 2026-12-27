package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlite"
)

const (
	defaultDB         = "./sidecar.db"
	defaultRegionsURL = "https://regions.onebusaway.org/regions-v3.json"
	commandNames      = "region, alert, study, survey, ghostbus, import, migrate, sequence, user, key, principal, or backup"

	// alertPushCmd names the `alert push` subcommand in its flag set and in
	// every error it returns, so the operator sees the command they typed.
	alertPushCmd = "alert push"
)

// run holds main's logic so tests can supply their own streams, arguments,
// and a temp database, entirely in-process -- no subprocess. It returns an
// error rather than exiting so main owns the only exit path.
//
// stdin feeds `user create`/`user passwd`'s --password-stdin and interactive
// prompt, `region set`'s --oba-api-key-stdin, and the document for `survey
// create/edit --file -` and `import --file -`; every other command ignores it.
//
// Database commands usually run against a freshly migrated schema.
// Survey previews, `backup verify`, and `region check-upstream`
// open an existing database read-only. `migrate status` reports the existing
// schema. `backup check` and `region inspect` run without opening a database.
// `migrate up` remains useful for explicit migration steps in deployments.
func run(stdin io.Reader, stdout, stderr io.Writer, args []string) error {
	fs := flag.NewFlagSet("sidecar-admin", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	dbPath := fs.String("db", envOrDefault("SIDECAR_DB", defaultDB), "path to the sqlite database file")
	regionsURL := fs.String("regions-url", envOrDefault("SIDECAR_REGIONS_URL", defaultRegionsURL), "URL of the regions directory document, used by 'region sync' and 'region inspect'")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.Usage()
			return nil
		}
		return err
	}

	rest := fs.Args()
	if len(rest) == 0 {
		return fmt.Errorf("missing command; expected %s", commandNames)
	}
	cmd, cmdArgs := rest[0], rest[1:]
	ctx := context.Background()
	if cmd == "backup" {
		return writeSubcommandHelp(stdout, backupCommand(ctx, stdout, *dbPath, cmdArgs))
	}

	if cmd == "region" && len(cmdArgs) > 0 {
		switch cmdArgs[0] {
		case "inspect":
			return writeSubcommandHelp(stdout, regionInspect(ctx, stdout, *regionsURL, cmdArgs[1:]))
		case "check-upstream":
			return writeSubcommandHelp(stdout, regionCheckUpstream(ctx, stdout, *dbPath, cmdArgs[1:]))
		}
	}

	var edit *surveyEditOptions
	if cmd == "survey" && len(cmdArgs) > 0 && cmdArgs[0] == "edit" {
		options, err := parseSurveyEdit(cmdArgs[1:])
		if err != nil {
			return writeSubcommandHelp(stdout, err)
		}
		edit = &options
	}
	dryRun := edit != nil && edit.dryRun
	openStore := sqlite.Open
	if dryRun {
		openStore = sqlite.OpenReadOnly
	}
	store, err := openStore(*dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			fmt.Fprintln(stderr, "sidecar-admin: close database:", closeErr)
		}
	}()

	// A survey preview cannot write. Migrate status must also see the
	// original schema so it can report pending migrations.
	if !dryRun && (cmd != "migrate" || len(cmdArgs) == 0 || cmdArgs[0] != "status") {
		if err := store.Migrate(); err != nil {
			return fmt.Errorf("migrate database: %w", err)
		}
	}

	now := time.Now()

	var cmdErr error
	switch cmd {
	case "region":
		cmdErr = runRegion(ctx, stdin, stdout, store, *regionsURL, now, cmdArgs)
	case "alert":
		cmdErr = runAlert(ctx, stdout, store, now, cmdArgs)
	case "study":
		cmdErr = runStudy(ctx, stdout, store, now, cmdArgs)
	case "survey":
		if edit != nil {
			cmdErr = surveyEdit(ctx, stdin, stdout, store, now, *edit)
		} else {
			cmdErr = runSurvey(ctx, stdin, stdout, store, now, cmdArgs)
		}
	case "ghostbus":
		cmdErr = ghostBusCmd(ctx, stdout, store, cmdArgs)
	case "import":
		cmdErr = runImport(ctx, stdin, stdout, store, now, cmdArgs)
	case "migrate":
		cmdErr = runMigrate(ctx, stdout, store, cmdArgs)
	case "sequence":
		cmdErr = runSequence(ctx, stdout, store, cmdArgs)
	case "user":
		cmdErr = runUser(ctx, stdin, stdout, stderr, store, now, cmdArgs)
	case "key":
		cmdErr = runKey(ctx, stdout, store, now, cmdArgs)
	case "principal":
		cmdErr = runPrincipal(ctx, stdout, store, now, cmdArgs)
	default:
		return fmt.Errorf("unknown command %q; expected %s", cmd, commandNames)
	}
	return writeSubcommandHelp(stdout, cmdErr)
}

func writeSubcommandHelp(stdout io.Writer, cmdErr error) error {
	var helpErr subcommandHelpError
	if errors.As(cmdErr, &helpErr) {
		_, writeErr := io.WriteString(stdout, helpErr.usage)
		return writeErr
	}
	return cmdErr
}

// envOrDefault returns the value of the environment variable key, or def if
// key is unset or empty.
func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// visitedFlags reports which flags on fs were actually set by the caller,
// distinguishing "absent" from "set to the zero value" -- the mechanism
// every partial-update command (region set, alert edit) depends on.
func visitedFlags(fs *flag.FlagSet) map[string]bool {
	seen := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	return seen
}

// subcommandHelpError carries formatted usage text produced when a subcommand
// FlagSet receives -h or --help. run unwraps it to write usage to stdout and
// return nil, matching top-level --help.
type subcommandHelpError struct {
	usage string
}

func (e subcommandHelpError) Error() string { return flag.ErrHelp.Error() }
func (e subcommandHelpError) Unwrap() error { return flag.ErrHelp }

// isHelpFlag reports whether arg invokes flag.FlagSet help handling.
func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "--h" || arg == "--help" || arg == "-help"
}

// parseFlagSet parses args with fs. On -h/--help it captures fs.Usage() rather
// than letting io.Discard swallow usage and failing with "flag: help requested".
func parseFlagSet(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			var buf strings.Builder
			fs.SetOutput(&buf)
			fs.Usage()
			fs.SetOutput(io.Discard)
			return subcommandHelpError{usage: buf.String()}
		}
		return err
	}
	return nil
}

// parseSubcommandFlags parses args with fs and refuses unexpected trailing
// positional arguments: flag.Parse stops at the first non-flag token, so a
// typo such as `dry-run` or `test` without `--` would otherwise run silently.
func parseSubcommandFlags(fs *flag.FlagSet, args []string) error {
	if err := parseFlagSet(fs, args); err != nil {
		return err
	}
	return rejectExtraArgs(fs.Name(), fs.Args())
}

// rejectExtraArgs refuses unexpected trailing positional arguments on
// flagless or single-ID subcommands.
func rejectExtraArgs(op string, extra []string) error {
	if len(extra) != 0 {
		return fmt.Errorf("%s: unexpected argument %q", op, extra[0])
	}
	return nil
}

// parseInstant requires an explicit UTC offset. A naive datetime is rejected
// rather than guessed: interpreting it in the server's local zone would
// place an alert hours from where the author meant, and the regions
// directory carries no timezone to fall back on. The error names the
// region's zone, or says it has none, using the same wording as the admin
// API's parseInstantJSON.
func parseInstant(s string, region regions.Region) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		// An empty Timezone is a region nobody has configured yet (the
		// directory sync stores ""), and "configured as :" would read like a
		// truncated sentence.
		zone := fmt.Sprintf("region %d is configured as %s", region.ID, region.Timezone)
		if region.Timezone == "" {
			zone = fmt.Sprintf("region %d has no configured timezone", region.ID)
		}
		return time.Time{}, fmt.Errorf(
			"%q must be RFC 3339 with an explicit offset (e.g. 2026-08-15T14:00:00-07:00); "+
				"%s: %w", s, zone, err)
	}
	return t.UTC(), nil
}

// parseIDArg extracts and parses the positional id argument shared by every
// subcommand that operates on a single existing record (alert show, survey
// edit, ...). op names the subcommand for the error message, e.g. "alert
// show"; noun is what the id identifies, e.g. "alert".
func parseIDArg(op, noun string, args []string) (int64, error) {
	if len(args) == 0 {
		article := "a"
		if strings.ContainsRune("aeiou", rune(noun[0])) {
			article = "an"
		}
		return 0, fmt.Errorf("%s requires %s %s id", op, article, noun)
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid %s id %q: %w", op, noun, args[0], err)
	}
	return id, nil
}

func parseAlertIDArg(op string, args []string) (int64, error) { return parseIDArg(op, "alert", args) }

// parseIDAndFlags parses a leading positional id followed by fs flags, while
// still handling a leading -h/--help before an id is given.
func parseIDAndFlags(op, noun string, fs *flag.FlagSet, args []string) (int64, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		return 0, parseFlagSet(fs, args[:1])
	}
	id, err := parseIDArg(op, noun, args)
	if err != nil {
		return 0, err
	}
	if parseErr := parseSubcommandFlags(fs, args[1:]); parseErr != nil {
		return 0, parseErr
	}
	return id, nil
}

// parseSingleIDArg is parseIDArg for subcommands that accept no trailing flags
// or positional arguments after the id.
func parseSingleIDArg(op, noun string, args []string) (int64, error) {
	id, err := parseIDArg(op, noun, args)
	if err != nil {
		return 0, err
	}
	if err := rejectExtraArgs(op, args[1:]); err != nil {
		return 0, err
	}
	return id, nil
}

// wrapNotFound frames a store-layer error about an existing record in terms
// of the subcommand and id the user supplied (e.g. "alert publish 1: alert
// not found"), rather than a second copy of the store's own operation name
// or the storage layer's internal wrapping (e.g. "sqlite: set published for
// alert 1"). errors.Is(result, notFound) still succeeds, since the sentinel
// is re-wrapped unchanged; any other error keeps the store's full detail,
// since that detail -- not a restatement of "op id" -- is what's needed to
// diagnose something unexpected. noun prefixes a sentinel whose own text
// lacks one (surveys.ErrNotFound reads just "not found"); "" for one that
// already names it (alerts.ErrNotFound reads "alert not found").
func wrapNotFound(op string, id int64, err, notFound error, noun string) error {
	if errors.Is(err, notFound) {
		return fmt.Errorf("%s %d: %s%w", op, id, noun, notFound)
	}
	return fmt.Errorf("%s %d: %w", op, id, err)
}

func wrapAlertErr(op string, id int64, err error) error {
	return wrapNotFound(op, id, err, alerts.ErrNotFound, "")
}

// formatInZone renders t in tz alongside UTC, so `alert list`/`alert show`
// never leave the reader to do zone math by hand. An empty or unrecognised
// tz falls back to UTC only.
func formatInZone(t time.Time, tz string) string {
	utc := t.UTC().Format(time.RFC3339)
	if tz == "" {
		return utc
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return utc
	}
	return fmt.Sprintf("%s (%s)", t.In(loc).Format(time.RFC3339), utc)
}

// ---------------------------------------------------------------------------
// region
// ---------------------------------------------------------------------------

func runRegion(ctx context.Context, stdin io.Reader, stdout io.Writer, store *sqlite.Store, regionsURL string, now time.Time, args []string) error {
	if len(args) == 0 {
		return errors.New("region requires a subcommand: list, set, sync, inspect, check-upstream")
	}
	switch args[0] {
	case "list":
		if err := rejectExtraArgs("region list", args[1:]); err != nil {
			return err
		}
		return regionList(ctx, stdout, store.Regions())
	case "set":
		return regionSet(ctx, stdin, store.Regions(), now, args[1:])
	case "sync":
		if err := rejectExtraArgs("region sync", args[1:]); err != nil {
			return err
		}
		return regionSync(ctx, store.Regions(), regionsURL, now)
	default:
		return fmt.Errorf("unknown region subcommand %q; expected list, set, sync, inspect, or check-upstream", args[0])
	}
}

func regionList(ctx context.Context, stdout io.Writer, repo regions.Repository) error {
	list, err := repo.List(ctx)
	if err != nil {
		return fmt.Errorf("region list: %w", err)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	for _, r := range list {
		centroid := "—"
		if r.Centroid != nil {
			centroid = fmt.Sprintf("%.4f,%.4f", r.Centroid.Lat, r.Centroid.Lon)
		}
		// A status word, never the key: `region list` output routinely ends
		// up pasted into issues and chat. The CLI only sees this region's own
		// column, not whether the server process has a default key, so an
		// empty column must not read as "broken" -- it may still work.
		key := "none (may inherit server default)"
		if r.OBAAPIKey != "" {
			key = "own key"
		}
		tz := r.Timezone
		if tz == "" {
			tz = "(not configured)"
		}
		// StripControlChars on the way out protects operator terminals even if
		// an older or directly-inserted row carries control or bidi runes.
		fmt.Fprintf(stdout, "%d\t%s\tactive=%t\tagency=%s\ttz=%s\tcentroid=%s\toba-key=%s\n",
			r.ID, regions.StripControlChars(r.Name), r.Active, r.DefaultAgencyID, tz, centroid, key)
	}
	return nil
}

// regionSet updates an existing region row only: regions come from the
// directory, so an unknown --id is an error, not an implicit insert. An
// omitted --agency-id/--timezone/--oba-api-key leaves that field unchanged by
// passing nil in LocalFieldPatch for an atomic read-merge-write in PatchLocalFields.
func regionSet(ctx context.Context, stdin io.Reader, repo regions.Repository, now time.Time, args []string) error {
	fs := flag.NewFlagSet("region set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	id := fs.Int64("id", 0, "region id (required)")
	agencyID := fs.String("agency-id", "", "default agency id for this region")
	timezone := fs.String("timezone", "", "IANA timezone for this region, e.g. America/Los_Angeles")
	obaKey := fs.String("oba-api-key", "", "OneBusAway REST API key for this region; empty clears it, otherwise prefer --oba-api-key-stdin")
	obaKeyStdin := fs.Bool("oba-api-key-stdin", false, "read the OneBusAway REST API key for this region from stdin")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	seen := visitedFlags(fs)
	if !seen["id"] {
		return errors.New("region set requires --id")
	}
	keyFlagSet := seen["oba-api-key"]
	if keyFlagSet && *obaKeyStdin {
		return errors.New("region set: use either --oba-api-key or --oba-api-key-stdin, not both")
	}

	var patch regions.LocalFieldPatch
	if seen["agency-id"] {
		if *agencyID != "" && strings.TrimSpace(*agencyID) == "" {
			return errors.New(`region set: --agency-id must not be whitespace only; pass "" to clear the default`)
		}
		v := *agencyID
		patch.DefaultAgencyID = &v
	}

	if seen["timezone"] {
		// Validated here, at the point of the mistake, rather than later
		// inside `alert list`/`alert create` where a typo would be far
		// less obvious.
		//
		// time.LoadLocation returns a nil error for both "" and "Local", so
		// neither is caught by the call below: "" would silently blank a
		// configured timezone, and "Local" would resolve to whatever zone
		// the invoking machine happens to have -- exactly the
		// machine-local dependence this design bans everywhere else. Both
		// are rejected explicitly rather than trusted to LoadLocation.
		if *timezone == "" {
			return errors.New("region set: --timezone must not be empty")
		}
		if *timezone == "Local" {
			return errors.New("region set: --timezone \"Local\" is machine-dependent; use an explicit IANA zone name")
		}
		if _, err := time.LoadLocation(*timezone); err != nil {
			return fmt.Errorf("region set: invalid --timezone %q: %w", *timezone, err)
		}
		v := *timezone
		patch.Timezone = &v
	}

	// Read through visitedFlags, not by testing for the empty string: an
	// explicit --oba-api-key "" must clear the key, while an omitted flag
	// must leave it untouched. Testing *obaKey == "" would conflate those two
	// and silently wipe the key on every unrelated `region set`.
	if keyFlagSet {
		if *obaKey != "" && strings.TrimSpace(*obaKey) == "" {
			return errors.New(`region set: --oba-api-key must not be whitespace only; pass "" to clear it`)
		}
		v := strings.TrimSpace(*obaKey)
		patch.OBAAPIKey = &v
	}
	if *obaKeyStdin {
		key, keyErr := readRegionKey(stdin)
		if keyErr != nil {
			return keyErr
		}
		patch.OBAAPIKey = &key
	}

	if _, err := repo.PatchLocalFields(ctx, *id, patch, now); err != nil {
		return fmt.Errorf("region set: %w", err)
	}
	return nil
}

func readRegionKey(stdin io.Reader) (string, error) {
	b, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("region set: read key from stdin: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", errors.New("region set: --oba-api-key-stdin read an empty key; use --oba-api-key \"\" to clear it")
	}
	return key, nil
}

func regionInspect(ctx context.Context, stdout io.Writer, directoryURL string, args []string) error {
	fs := flag.NewFlagSet("region inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	expectedRegion := fs.Int64("expect-region", 0, "require a region with this ID in the directory")
	expectedHost := fs.String("expect-sidecar-host", "", "require this hostname for the expected region's Sidecar URL")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	seen := visitedFlags(fs)
	host := strings.TrimSpace(*expectedHost)
	if *expectedRegion < 0 {
		return errors.New("region inspect: --expect-region must be non-negative")
	}
	if seen["expect-sidecar-host"] && (!seen["expect-region"] || host == "") {
		return errors.New("region inspect: --expect-sidecar-host requires a hostname and --expect-region")
	}

	directory, err := regions.NewClient(directoryURL, regions.DefaultClientOptions()).Fetch(ctx)
	if err != nil {
		return fmt.Errorf("region inspect: %w", err)
	}
	if seen["expect-region"] {
		if err := checkDirectoryRegion(directory, *expectedRegion, host); err != nil {
			return err
		}
	}
	sort.Slice(directory, func(i, j int) bool { return directory[i].ID < directory[j].ID })
	for _, r := range directory {
		if _, err := fmt.Fprintf(stdout, "%d\t%s\tactive=%t\toba=%s\tsidecar=%s\n",
			r.ID, regions.StripControlChars(r.Name), r.Active,
			regions.StripControlChars(directoryHostname(r.OBABaseURL)), regions.StripControlChars(directoryHostname(r.SidecarBaseURL))); err != nil {
			return err
		}
	}
	return nil
}

func checkDirectoryRegion(directory []regions.Region, id int64, expectedHost string) error {
	for _, r := range directory {
		if r.ID != id {
			continue
		}
		if host := directoryHostname(r.SidecarBaseURL); expectedHost != "" && !strings.EqualFold(expectedHost, host) {
			return fmt.Errorf("region inspect: region %d has Sidecar host %q, expected Sidecar host %q", id, host, expectedHost)
		}
		return nil
	}
	return fmt.Errorf("region inspect: region %d is missing from the directory", id)
}

func directoryHostname(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func regionSync(ctx context.Context, repo regions.Repository, url string, now time.Time) error {
	client := regions.NewClient(url, regions.DefaultClientOptions())
	if err := regions.Sync(ctx, client, repo, func() time.Time { return now }); err != nil {
		return fmt.Errorf("region sync: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// alert
// ---------------------------------------------------------------------------

func runAlert(ctx context.Context, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	if len(args) == 0 {
		return errors.New("alert requires a subcommand: create, list, show, edit, publish, unpublish, delete, translate, push, pushes")
	}
	cmd, cmdArgs := args[0], args[1:]
	switch cmd {
	case "create":
		return alertCreate(ctx, stdout, store, now, cmdArgs)
	case "list":
		return alertList(ctx, stdout, store, cmdArgs)
	case "show":
		return alertShow(ctx, stdout, store, cmdArgs)
	case "edit":
		return alertEdit(ctx, store, now, cmdArgs)
	case "publish":
		return alertSetPublished(ctx, store, now, cmdArgs, true)
	case "unpublish":
		return alertSetPublished(ctx, store, now, cmdArgs, false)
	case "delete":
		return alertDelete(ctx, store, cmdArgs)
	case "translate":
		return alertTranslate(ctx, store, now, cmdArgs)
	case "push":
		return alertPush(ctx, stdout, store, now, cmdArgs)
	case "pushes":
		return alertPushes(ctx, stdout, store, cmdArgs)
	default:
		return fmt.Errorf("unknown alert subcommand %q; expected create, list, show, edit, publish, unpublish, delete, translate, push, or pushes", cmd)
	}
}

// alertCreate validates the whole request -- region, timestamps, window,
// resolved agency id, enums -- before making any repository call, so a
// rejected create never leaves a partial row behind.
func alertCreate(ctx context.Context, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	fs := flag.NewFlagSet("alert create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionID := fs.Int64("region", 0, "region id (required)")
	header := fs.String("header", "", "alert header text (required)")
	start := fs.String("start", "", "alert start time, RFC 3339 with an explicit offset (required)")
	description := fs.String("description", "", "alert description text")
	url := fs.String("url", "", "informational URL")
	end := fs.String("end", "", "alert end time, RFC 3339 with an explicit offset")
	agencyID := fs.String("agency-id", "", "agency id; defaults to the region's configured default")
	cause := fs.String("cause", "", "GTFS-realtime cause, e.g. CONSTRUCTION")
	effect := fs.String("effect", "", "GTFS-realtime effect, e.g. DETOUR")
	severity := fs.String("severity", "", "GTFS-realtime severity, e.g. WARNING")
	isTest := fs.Bool("test", false, "mark this alert as a test alert")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	seen := visitedFlags(fs)

	var missing []string
	for _, name := range []string{"region", "header", "start"} {
		if !seen[name] {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("alert create requires %s", strings.Join(missing, ", "))
	}
	if urlErr := alerts.ValidateURL(*url); urlErr != nil {
		return fmt.Errorf("alert create: --%w", urlErr)
	}
	if strings.TrimSpace(*header) == "" {
		return errors.New("alert create: --header cannot be empty")
	}
	if *description != "" && strings.TrimSpace(*description) == "" {
		return errors.New(`alert create: --description must not be whitespace only; pass "" for no description`)
	}

	reg, err := store.Regions().Get(ctx, *regionID)
	if err != nil {
		return fmt.Errorf("alert create: %w", err)
	}

	startTime, err := parseInstant(*start, reg)
	if err != nil {
		return fmt.Errorf("alert create: %w", err)
	}

	var endTime *time.Time
	if seen["end"] {
		endInstant, endErr := parseInstant(*end, reg)
		if endErr != nil {
			return fmt.Errorf("alert create: %w", endErr)
		}
		endTime = &endInstant
	}

	if winErr := alerts.ValidateWindow(startTime, endTime, now); winErr != nil {
		return fmt.Errorf("alert create: %w", winErr)
	}

	// agency_id resolves at author time: a non-blank --agency-id, else the
	// region's default, as the admin API does. The resolved value is what
	// gets stored, so the stored alert never changes underneath a later
	// directory sync or region default change.
	resolvedAgencyID := reg.DefaultAgencyID
	if strings.TrimSpace(*agencyID) != "" {
		resolvedAgencyID = *agencyID
	}
	if strings.TrimSpace(resolvedAgencyID) == "" {
		return fmt.Errorf(
			"alert create: region %d has no default agency id.\n"+
				"  Set one:              sidecar-admin --db <db> region set --id %d --agency-id <agency>\n"+
				"  Or pass it per-alert: --agency-id <agency>",
			*regionID, *regionID)
	}

	causeName, err := alerts.ParseCause(*cause)
	if err != nil {
		return fmt.Errorf("alert create: %w", err)
	}
	effectName, err := alerts.ParseEffect(*effect)
	if err != nil {
		return fmt.Errorf("alert create: %w", err)
	}
	severityName, err := alerts.ParseSeverity(*severity)
	if err != nil {
		return fmt.Errorf("alert create: %w", err)
	}

	a, err := store.Alerts().Create(ctx, alerts.NewAlert{
		RegionID:        *regionID,
		AgencyID:        resolvedAgencyID,
		HeaderText:      *header,
		DescriptionText: *description,
		URL:             *url,
		Cause:           causeName,
		Effect:          effectName,
		Severity:        severityName,
		StartTime:       startTime,
		EndTime:         endTime,
		IsTest:          *isTest,
	}, now)
	if err != nil {
		return fmt.Errorf("alert create: %w", err)
	}

	fmt.Fprintf(stdout, "created alert %d\n", a.ID)
	return nil
}

// alertList requires exactly one of --region or --all: region 0 is a real
// region (Tampa Bay), so a default that silently means "all" would make
// `alert list` with no flags an easy way to think you scoped to a region
// when you didn't, and there is no zero value that safely means "all".
func alertList(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	fs := flag.NewFlagSet("alert list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionID := fs.Int64("region", 0, "list only this region's alerts")
	all := fs.Bool("all", false, "list alerts across every region")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	seen := visitedFlags(fs)

	if seen["region"] && *all {
		return errors.New("alert list: specify only one of --region or --all")
	}
	if !seen["region"] && !*all {
		return errors.New("alert list: specify --region N or --all")
	}

	filter := alerts.ListFilter{}
	if seen["region"] {
		filter.RegionID = regionID
	}

	list, err := store.Alerts().List(ctx, filter)
	if err != nil {
		return fmt.Errorf("alert list: %w", err)
	}

	regionCache := map[int64]regions.Region{}
	for _, a := range list {
		reg, ok := regionCache[a.RegionID]
		if !ok {
			reg, err = store.Regions().Get(ctx, a.RegionID)
			if err != nil {
				return fmt.Errorf("alert list: region %d: %w", a.RegionID, err)
			}
			regionCache[a.RegionID] = reg
		}
		fmt.Fprintf(stdout, "%d\tregion=%d\tpublished=%t\ttest=%t\tstart=%s\t%s\n",
			a.ID, a.RegionID, a.Published, a.IsTest, formatInZone(a.StartTime, reg.Timezone), a.HeaderText)
	}
	return nil
}

// alertShowStore is the slice of *sqlite.Store that alertShow depends on,
// factored out so a test can supply a Regions() repository that fails with
// something other than regions.ErrNotFound -- exercising the branch that
// must surface an unexpected failure rather than swallow it. *sqlite.Store
// satisfies this implicitly.
type alertShowStore interface {
	Alerts() alerts.Repository
	Regions() regions.Repository
}

func alertShow(ctx context.Context, stdout io.Writer, store alertShowStore, args []string) error {
	id, err := parseSingleIDArg("alert show", "alert", args)
	if err != nil {
		return err
	}

	a, err := store.Alerts().Get(ctx, id)
	if err != nil {
		return wrapAlertErr("alert show", id, err)
	}

	// A missing region is tolerated (formatInZone degrades to UTC-only), but
	// any other failure -- a corrupt database, a cancelled context -- must
	// not be treated the same way: silently printing the alert in UTC and
	// exiting 0 would hide the real problem from whoever is looking at this
	// output.
	tz := ""
	reg, err := store.Regions().Get(ctx, a.RegionID)
	switch {
	case err == nil:
		tz = reg.Timezone
	case errors.Is(err, regions.ErrNotFound):
		// fall through with tz == "" (UTC only).
	default:
		return fmt.Errorf("alert show: region %d: %w", a.RegionID, err)
	}

	fmt.Fprintf(stdout, "id: %d\n", a.ID)
	fmt.Fprintf(stdout, "region: %d\n", a.RegionID)
	fmt.Fprintf(stdout, "agency: %s\n", a.AgencyID)
	fmt.Fprintf(stdout, "published: %t\n", a.Published)
	fmt.Fprintf(stdout, "test: %t\n", a.IsTest)
	fmt.Fprintf(stdout, "header: %s\n", a.HeaderText)
	fmt.Fprintf(stdout, "description: %s\n", a.DescriptionText)
	fmt.Fprintf(stdout, "url: %s\n", a.URL)
	fmt.Fprintf(stdout, "cause: %s\n", a.Cause)
	fmt.Fprintf(stdout, "effect: %s\n", a.Effect)
	fmt.Fprintf(stdout, "severity: %s\n", a.Severity)
	fmt.Fprintf(stdout, "start: %s\n", formatInZone(a.StartTime, tz))
	if a.EndTime != nil {
		fmt.Fprintf(stdout, "end: %s\n", formatInZone(*a.EndTime, tz))
	} else {
		fmt.Fprintf(stdout, "end: (none; feed falls back to %s after start)\n", alerts.DefaultDuration)
	}
	for _, t := range a.Translations {
		mark := ""
		if a.TranslationStale(t) {
			mark = "(stale; withheld from the feed) "
		}
		fmt.Fprintf(stdout, "translation[%s/%s]: %s%s\n", t.Language, t.Field, mark, t.Text)
	}
	return nil
}

// alertEdit applies patch semantics: an omitted flag leaves the value
// unchanged, --url "" clears the URL, and --no-end reverts to the default
// fallback duration (distinct from omitting --end, which leaves the end
// time alone). The resulting window is validated against the *merged*
// view -- current row plus patch -- before any write, so e.g. editing only
// --end still gets checked against the alert's existing start.
func alertEdit(ctx context.Context, store *sqlite.Store, now time.Time, args []string) error {
	fs := flag.NewFlagSet("alert edit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	header := fs.String("header", "", "alert header text")
	description := fs.String("description", "", "alert description text")
	url := fs.String("url", "", "informational URL; pass an empty string to clear it")
	start := fs.String("start", "", "alert start time, RFC 3339 with an explicit offset")
	end := fs.String("end", "", "alert end time, RFC 3339 with an explicit offset")
	noEnd := fs.Bool("no-end", false, "clear the end time, reverting to the default fallback duration")
	agencyID := fs.String("agency-id", "", "agency id")
	cause := fs.String("cause", "", "GTFS-realtime cause")
	effect := fs.String("effect", "", "GTFS-realtime effect")
	severity := fs.String("severity", "", "GTFS-realtime severity")
	test := fs.Bool("test", false, "mark this alert as a test alert")
	noTest := fs.Bool("no-test", false, "unmark this alert as a test alert")
	id, err := parseIDAndFlags("alert edit", "alert", fs, args)
	if err != nil {
		return err
	}
	seen := visitedFlags(fs)

	if seen["end"] && *noEnd {
		return errors.New("alert edit: specify only one of --end or --no-end")
	}
	if seen["test"] && seen["no-test"] {
		return errors.New("alert edit: specify only one of --test or --no-test")
	}

	current, err := store.Alerts().Get(ctx, id)
	if err != nil {
		return wrapAlertErr("alert edit", id, err)
	}
	reg, err := store.Regions().Get(ctx, current.RegionID)
	if err != nil {
		return fmt.Errorf("alert edit: %w", err)
	}

	var patch alerts.Patch

	effectiveStart := current.StartTime
	if seen["start"] {
		startInstant, startErr := parseInstant(*start, reg)
		if startErr != nil {
			return fmt.Errorf("alert edit: %w", startErr)
		}
		patch.StartTime = &startInstant
		effectiveStart = startInstant
	}

	effectiveEnd := current.EndTime
	switch {
	case *noEnd:
		patch.ClearEndTime = true
		effectiveEnd = nil
	case seen["end"]:
		endInstant, endErr := parseInstant(*end, reg)
		if endErr != nil {
			return fmt.Errorf("alert edit: %w", endErr)
		}
		patch.EndTime = &endInstant
		effectiveEnd = &endInstant
	}

	if winErr := alerts.ValidateWindow(effectiveStart, effectiveEnd, now); winErr != nil {
		return fmt.Errorf("alert edit: %w", winErr)
	}

	if seen["header"] {
		if strings.TrimSpace(*header) == "" {
			return errors.New("alert edit: --header cannot be empty")
		}
		patch.HeaderText = header
	}
	if seen["description"] {
		if *description != "" && strings.TrimSpace(*description) == "" {
			return errors.New(`alert edit: --description must not be whitespace only; pass "" to clear it`)
		}
		patch.DescriptionText = description
	}
	if seen["url"] {
		if urlErr := alerts.ValidateURL(*url); urlErr != nil {
			return fmt.Errorf("alert edit: --%w", urlErr)
		}
		patch.URL = url
	}
	if seen["agency-id"] {
		if strings.TrimSpace(*agencyID) == "" {
			return errors.New("alert edit: --agency-id cannot be empty")
		}
		patch.AgencyID = agencyID
	}
	if seen["cause"] {
		name, causeErr := alerts.ParseCause(*cause)
		if causeErr != nil {
			return fmt.Errorf("alert edit: %w", causeErr)
		}
		patch.Cause = &name
	}
	if seen["effect"] {
		name, effectErr := alerts.ParseEffect(*effect)
		if effectErr != nil {
			return fmt.Errorf("alert edit: %w", effectErr)
		}
		patch.Effect = &name
	}
	if seen["severity"] {
		name, severityErr := alerts.ParseSeverity(*severity)
		if severityErr != nil {
			return fmt.Errorf("alert edit: %w", severityErr)
		}
		patch.Severity = &name
	}
	// Branch on whether --test/--no-test were passed at all, not on their
	// values: `--test=false` must clear IsTest, not be mistaken for the flag
	// being absent (which is what `if *test` did -- a silent no-op that let
	// a verified test alert stay flagged as test after an author explicitly
	// tried to promote it to real).
	//
	// --no-test's whole job is to clear IsTest, so --no-test/--no-test=true
	// do that. --no-test=false is the regression this replaces: an earlier
	// fix computed `v := !*noTest` here, so --no-test=false (the standard Go
	// boolean-flag spelling for "don't do what this flag does") evaluated to
	// v=true and *set* IsTest instead of leaving it alone -- a published,
	// rider-visible alert edited with `--no-test=false` would silently
	// vanish from the public feed. There is no reading of "decline to
	// unmark this as test" that means "mark it as test", so --no-test=false
	// is treated as a no-op (leaves IsTest whatever it already was) rather
	// than inverted.
	if seen["test"] {
		v := *test
		patch.IsTest = &v
	} else if seen["no-test"] && *noTest {
		v := false
		patch.IsTest = &v
	}

	if _, err := store.Alerts().Update(ctx, id, patch, now); err != nil {
		return wrapAlertErr("alert edit", id, err)
	}
	return nil
}

func alertSetPublished(ctx context.Context, store *sqlite.Store, now time.Time, args []string, published bool) error {
	op := "alert publish"
	if !published {
		op = "alert unpublish"
	}
	id, err := parseSingleIDArg(op, "alert", args)
	if err != nil {
		return err
	}
	if err := store.Alerts().SetPublished(ctx, id, published, now); err != nil {
		return wrapAlertErr(op, id, err)
	}
	return nil
}

func alertDelete(ctx context.Context, store *sqlite.Store, args []string) error {
	id, err := parseSingleIDArg("alert delete", "alert", args)
	if err != nil {
		return err
	}
	if err := store.Alerts().Delete(ctx, id); err != nil {
		return wrapAlertErr("alert delete", id, err)
	}
	return nil
}

// translateLanguage validates and normalizes alert translate's --language.
// The schema refuses an "en" translation row, so English is rejected up front
// rather than surfacing the CHECK constraint's driver error.
func translateLanguage(given bool, raw string) (string, error) {
	lang := alerts.NormalizeLanguage(raw)
	if !given || lang == "" {
		return "", errors.New("alert translate requires --language")
	}
	if lang == "en" {
		return "", errors.New("alert translate: --language must be a non-English BCP-47 tag; use alert edit for the English text")
	}
	return lang, nil
}

// alertTranslate stores SourceSHA256 of the *current* English text for each
// field being translated. Editing the English afterwards changes its hash,
// which makes the translation stale and the feed withholds it -- see
// internal/alerts/feed.go's translated().
func alertTranslate(ctx context.Context, store *sqlite.Store, now time.Time, args []string) error {
	fs := flag.NewFlagSet("alert translate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	language := fs.String("language", "", "BCP-47 language tag (required)")
	header := fs.String("header", "", "translated header text")
	description := fs.String("description", "", "translated description text")
	id, err := parseIDAndFlags("alert translate", "alert", fs, args)
	if err != nil {
		return err
	}
	seen := visitedFlags(fs)

	lang, err := translateLanguage(seen["language"], *language)
	if err != nil {
		return err
	}
	if !seen["header"] && !seen["description"] {
		return errors.New("alert translate requires --header and/or --description")
	}
	if seen["header"] && strings.TrimSpace(*header) == "" {
		return errors.New("alert translate: --header cannot be empty")
	}
	if seen["description"] && strings.TrimSpace(*description) == "" {
		return errors.New("alert translate: --description cannot be empty")
	}

	current, err := store.Alerts().Get(ctx, id)
	if err != nil {
		return wrapAlertErr("alert translate", id, err)
	}

	var fields []alerts.Translation
	for _, f := range []struct {
		flag, text, source string
		field              alerts.Field
	}{
		{"header", *header, current.HeaderText, alerts.FieldHeader},
		{"description", *description, current.DescriptionText, alerts.FieldDescription},
	} {
		if !seen[f.flag] {
			continue
		}
		fields = append(fields, alerts.Translation{
			Language:     lang,
			Field:        f.field,
			Text:         f.text,
			SourceSHA256: alerts.SourceHash(f.source),
			Status:       alerts.TranslationEdited,
			TranslatedAt: &now,
		})
	}
	if err := store.Alerts().UpsertTranslations(ctx, id, fields, now); err != nil {
		return fmt.Errorf("alert translate: %w", err)
	}
	return nil
}

// alertPush queues a push of a published alert (design spec §2.11). The CLI
// never talks to the running server: it writes a queued row that the
// server's dispatcher claims on its next tick, which is what the success
// message explains -- nothing has been sent when this returns. The id comes
// first, as it does for every other alert subcommand: `alert push 3
// --audience test`.
func alertPush(ctx context.Context, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	fs := flag.NewFlagSet(alertPushCmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	audienceFlag := fs.String("audience", string(alertpush.AudienceAll),
		"who receives it: all (every registered device in the region) or test (admin-marked test devices only); a test alert always uses test")
	if len(args) > 0 && isHelpFlag(args[0]) {
		return parseFlagSet(fs, args[:1])
	}
	id, err := parseAlertIDArg(alertPushCmd, args)
	if err != nil {
		return err
	}
	if parseErr := parseFlagSet(fs, args[1:]); parseErr != nil {
		return fmt.Errorf("%s: %w", alertPushCmd, parseErr)
	}
	if extraErr := rejectExtraArgs(alertPushCmd, fs.Args()); extraErr != nil {
		return extraErr
	}

	audience, err := alertpush.ParseAudience(*audienceFlag)
	if err != nil {
		return fmt.Errorf("alert push: %w", err)
	}

	enq := &alertpush.Enqueuer{Repo: store.AlertPushes(), Alerts: store.Alerts(), PushRegs: store.PushRegs()}
	p, err := enq.Enqueue(ctx, id, audience, nil, now)
	if err != nil {
		return wrapAlertErr(alertPushCmd, id, err)
	}
	fmt.Fprintf(stdout, "queued push %d for alert %d (audience %s); the sidecar server sends it on its next dispatcher tick (within 15s), or marks it failed if no push transport is configured\n", p.ID, id, p.Audience)
	return nil
}

// alertPushes lists an alert's pushes, newest first. Timestamps print in UTC
// rather than the region's zone: this is send-machinery bookkeeping read
// next to server logs, not rider-facing scheduling like `alert show`.
func alertPushes(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	id, err := parseSingleIDArg("alert pushes", "alert", args)
	if err != nil {
		return err
	}
	// Distinguish "no such alert" from "that alert has never been pushed";
	// ListByAlert answers both with an empty slice.
	if _, getErr := store.Alerts().Get(ctx, id); getErr != nil {
		return wrapAlertErr("alert pushes", id, getErr)
	}
	list, err := store.AlertPushes().ListByAlert(ctx, id)
	if err != nil {
		return fmt.Errorf("alert pushes %d: %w", id, err)
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no pushes")
		return nil
	}
	fmt.Fprintf(stdout, "%-6s %-9s %-8s %8s %9s %6s  %-20s  %s\n",
		"id", "status", "audience", "devices", "submitted", "failed", "created", "last error")
	for _, p := range list {
		fmt.Fprintf(stdout, "%-6d %-9s %-8s %8d %9d %6d  %-20s  %s\n",
			p.ID, p.Status, p.Audience, p.DeviceCount, p.SubmittedCount, p.FailedCount,
			p.CreatedAt.UTC().Format(time.RFC3339), p.LastError)
	}
	return nil
}

// ---------------------------------------------------------------------------
// migrate
// ---------------------------------------------------------------------------

func runMigrate(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	if len(args) == 0 {
		return errors.New("migrate requires a subcommand: up, status")
	}
	switch args[0] {
	case "up":
		if err := rejectExtraArgs("migrate up", args[1:]); err != nil {
			return err
		}
		// run already migrated to latest before dispatch; this is here for
		// explicit, scriptable use (e.g. a deploy step) and is a no-op when
		// already current.
		if err := store.Migrate(); err != nil {
			return fmt.Errorf("migrate up: %w", err)
		}
		fmt.Fprintln(stdout, "database is up to date")
		return nil
	case "status":
		if err := rejectExtraArgs("migrate status", args[1:]); err != nil {
			return err
		}
		statuses, err := store.MigrationStatuses(ctx)
		if err != nil {
			return fmt.Errorf("migrate status: %w", err)
		}
		pending := 0
		for _, s := range statuses {
			state := "applied"
			if s.Pending {
				state = "pending"
				pending++
			}
			fmt.Fprintf(stdout, "%d\t%s\n", s.Version, state)
		}
		if pending == 0 {
			fmt.Fprintln(stdout, "up to date")
		}
		return nil
	default:
		return fmt.Errorf("unknown migrate subcommand %q; expected up or status", args[0])
	}
}
