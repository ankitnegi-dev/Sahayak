// Command chat is a terminal REPL for manually testing the conversation engine.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/config"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/limits"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "chat: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if cfg.DB.URL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}

	if strings.Contains(strings.ToLower(cfg.DB.URL), "prod") {
		return fmt.Errorf("refusing to run against a production database")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DB.URL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	// Goose version check.
	migrationCount, err := countMigrationFiles("migrations")
	if err != nil {
		return fmt.Errorf("count migrations: %w", err)
	}
	var dbVersion int
	err = pool.QueryRow(ctx, "SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = true").Scan(&dbVersion)
	if err != nil {
		return fmt.Errorf("read goose version: %w", err)
	}
	if dbVersion != migrationCount {
		return fmt.Errorf("goose version mismatch: db=%d migrations=%d", dbVersion, migrationCount)
	}

	// Idempotent setup: GetOrCreateUserByPhone for parent and child.
	parentUser, err := store.NewStore(pool).Queries().GetOrCreateUserByPhone(ctx, store.GetOrCreateUserByPhoneParams{
		Phone:    "+919999999999",
		Role:     "parent",
		Language: "hi",
	})
	if err != nil {
		return fmt.Errorf("get/create parent: %w", err)
	}
	parentID := parentUser.ID.String()

	childUser, err := store.NewStore(pool).Queries().GetOrCreateUserByPhone(ctx, store.GetOrCreateUserByPhoneParams{
		Phone:    "+918888888888",
		Role:     "child",
		Language: "hi",
	})
	if err != nil {
		return fmt.Errorf("get/create child: %w", err)
	}
	childID := childUser.ID.String()

	// Upsert saved places.
	places := map[string]string{"ghar": "123 Main Street", "mandir": "Temple Road"}
	for label, addr := range places {
		_, err := store.NewStore(pool).Queries().UpsertSavedPlace(ctx, store.UpsertSavedPlaceParams{
			UserID:  parentUser.ID,
			Label:   label,
			Address: addr,
		})
		if err != nil {
			return fmt.Errorf("upsert place %s: %w", label, err)
		}
	}

	// Upsert active family link.
	_, err = store.NewStore(pool).Queries().LinkFamily(ctx, store.LinkFamilyParams{
		ChildID:  childUser.ID,
		ParentID: parentUser.ID,
		Status:   "active",
	})
	if err != nil {
		return fmt.Errorf("link family: %w", err)
	}

	// Check link status.
	links, err := store.NewStore(pool).Queries().ListFamilyLinks(ctx, childUser.ID)
	if err != nil {
		return fmt.Errorf("list family links: %w", err)
	}
	linkStatus := "none"
	for _, l := range links {
		if l.ParentID == parentUser.ID {
			linkStatus = l.Status
		}
	}

	printLine("Parent ID: %s", parentID)
	printLine("Child ID:  %s", childID)
	printLine("Family link status: %s", linkStatus)
	printLine("Saved places: ghar, mandir")

	// Choose extractor.
	var extractor llm.Extractor
	if cfg.Secrets.AnthropicAPIKey != "" {
		extractor = llm.NewClaude(llm.ClaudeConfig{APIKey: cfg.Secrets.AnthropicAPIKey})
		printLine("Using Claude for intent extraction")
	} else {
		extractor = llm.FakeExtractor{}
		printLine("Using FakeExtractor (set ANTHROPIC_API_KEY for Claude)")
	}

	st := store.NewStore(pool)
	safetyChecker := safety.NewChecker(st, safety.RealClock{}, safety.DefaultConfig())
	chatNotifier := &ChatNotifier{}
	engine := conversation.NewEngine(st, extractor, &conversation.FakeBooker{}, safetyChecker, chatNotifier, nil)

	printLine("Type messages (or 'quit' to exit):")
	printLine("")

	scanner := bufio.NewScanner(os.Stdin)
	for {
		printPrompt()
		if !scanner.Scan() {
			break
		}
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		if text == "quit" || text == "exit" {
			break
		}

		// Handle /approve and /deny commands (acting as child).
		if strings.HasPrefix(text, "/approve ") {
			code := strings.TrimSpace(strings.TrimPrefix(text, "/approve "))
			approval, err := engine.DecideApproval(ctx, childID, code, true)
			if err != nil {
				printError(err)
			} else {
				printLine("Approved: %s (pickup: %s, drop: %s)", approval.ShortCode, approval.Pickup, approval.Drop)
			}
			// Print any notifier messages.
			for _, m := range chatNotifier.Drain() {
				printLine("Notifier: %s", m)
			}
			continue
		}
		if strings.HasPrefix(text, "/deny ") {
			code := strings.TrimSpace(strings.TrimPrefix(text, "/deny "))
			approval, err := engine.DecideApproval(ctx, childID, code, false)
			if err != nil {
				printError(err)
			} else {
				printLine("Denied: %s", approval.ShortCode)
			}
			for _, m := range chatNotifier.Drain() {
				printLine("Notifier: %s", m)
			}
			continue
		}
		if text == "/limits" {
			// Print limits.
			row, err := st.Queries().GetLimits(ctx, parentUser.ID)
			if err != nil {
				// Use the same defaults the safety layer uses when no row exists.
				defaults := safety.DefaultConfig()
				printLine("Limits: (defaults) per_ride=%d paise, daily=%d paise, hours=%02d-%02d, kill_switch=false",
					defaults.DefaultPerRideCapPaise, defaults.DefaultDailyCapPaise,
					defaults.DefaultAllowedHoursStart, defaults.DefaultAllowedHoursEnd)
			} else {
				printLine("Limits: per_ride=%d paise, daily=%d paise, hours=%d-%d, kill_switch=%v",
					row.PerRideCapPaise, row.DailyCapPaise, row.AllowedHoursStart, row.AllowedHoursEnd, row.KillSwitch)
			}
			// Spend today.
			istStart := startOfISTDay(time.Now())
			spend, err := st.Queries().SumTodaySpend(ctx, store.SumTodaySpendParams{
				UserID:    parentUser.ID,
				CreatedAt: pgtype.Timestamptz{Time: istStart, Valid: true},
			})
			if err != nil {
				printError(err)
				continue
			}
			count, err := st.Queries().CountTodayBookings(ctx, store.CountTodayBookingsParams{
				UserID:    parentUser.ID,
				CreatedAt: pgtype.Timestamptz{Time: istStart, Valid: true},
			})
			if err != nil {
				printError(err)
				continue
			}
			printLine("Spend today: %d paise, Bookings today: %d", spend, count)
			continue
		}
		if strings.HasPrefix(text, "/killswitch") {
			parts := strings.Fields(text)
			if len(parts) < 2 {
				printLine("Usage: /killswitch on|off")
				continue
			}
			val := parts[1] == "on"
			row, err := limits.SetKillSwitch(ctx, st, parentID, val)
			if err != nil {
				printError(err)
				continue
			}
			printLine("Kill switch: %v", row.KillSwitch)
			continue
		}
		if text == "/reset" {
			if err := resetConversation(ctx, pool, parentID); err != nil {
				printError(err)
				continue
			}
			printLine("Conversation reset to idle.")
			continue
		}

		reply, err := engine.Handle(ctx, parentID, text)
		if err != nil {
			printError(err)
			continue
		}
		printLine("Bot: %s", reply.Text)

		// Print any notifier messages.
		for _, m := range chatNotifier.Drain() {
			printLine("Notifier: %s", m)
		}

		// Show current state.
		var state string
		if err := pool.QueryRow(ctx, "SELECT state FROM conversations WHERE user_id = $1", parentID).Scan(&state); err != nil {
			printError(err)
			continue
		}
		printLine("  [state: %s]", state)
	}

	printLine("Goodbye!")
	return nil
}

func countMigrationFiles(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".sql" {
			count++
		}
	}
	return count, nil
}

// ChatNotifier records and prints notifier messages.
type ChatNotifier struct {
	messages []string
}

func (n *ChatNotifier) Notify(_ context.Context, toUserID string, text string) error {
	n.messages = append(n.messages, fmt.Sprintf("[%s] %s", toUserID, text))
	return nil
}

func (n *ChatNotifier) NotifyApproval(_ context.Context, toUserID, destination, code string) error {
	n.messages = append(n.messages, fmt.Sprintf("[%s] %s", toUserID, conversation.ApprovalMessage(destination, code)))
	return nil
}

func (n *ChatNotifier) Drain() []string {
	msgs := n.messages
	n.messages = nil
	return msgs
}

func startOfISTDay(now time.Time) time.Time {
	ist := time.FixedZone("IST", 5*3600+1800)
	t := now.In(ist)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, ist)
}
