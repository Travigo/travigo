package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/redis_client"
	"github.com/urfave/cli/v2"
)

// Daily counts are best effort. Only fixed operation/outcome labels and a
// HyperLogLog sketch are retained. Never record tool arguments or responses.
func usageKeys(day time.Time) (string, string) {
	prefix := "travigo:mcp:usage:{" + day.UTC().Format(time.DateOnly) + "}:"
	return prefix + "calls", prefix + "users"
}

func recordUsage(client *redis.Client, day time.Time, user, op, outcome string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	counts, users := usageKeys(day)
	expires := day.UTC().Truncate(24*time.Hour).AddDate(0, 0, 30)
	_, err := client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HIncrBy(ctx, counts, op+":"+outcome, 1)
		p.ExpireAt(ctx, counts, expires)
		p.PFAdd(ctx, users, user)
		p.ExpireAt(ctx, users, expires)
		return nil
	})
	return err
}

type dailyUsage struct {
	Date  string            `json:"date_utc"`
	Users int64             `json:"approximate_users"`
	Calls map[string]string `json:"calls_by_tool_and_outcome"`
}

func readUsage(ctx context.Context, client *redis.Client, day time.Time) (dailyUsage, error) {
	counts, users := usageKeys(day)
	p := client.Pipeline()
	calls := p.HGetAll(ctx, counts)
	n := p.PFCount(ctx, users)
	_, err := p.Exec(ctx)
	return dailyUsage{day.UTC().Format(time.DateOnly), n.Val(), calls.Val()}, err
}
func usageCommand() *cli.Command {
	return &cli.Command{Name: "usage", Usage: "Report daily MCP usage in UTC as JSON lines", Flags: []cli.Flag{&cli.IntFlag{Name: "days", Value: 7}}, Action: func(c *cli.Context) error {
		days := c.Int("days")
		if days < 1 || days > 30 {
			return errors.New("days must be between 1 and 30")
		}
		if err := redis_client.Connect(); err != nil {
			return err
		}
		defer redis_client.Client.Close()
		now := time.Now().UTC()
		enc := json.NewEncoder(os.Stdout)
		for i := 0; i < days; i++ {
			u, err := readUsage(c.Context, redis_client.Client, now.AddDate(0, 0, -i))
			if err != nil {
				return err
			}
			if err := enc.Encode(u); err != nil {
				return err
			}
		}
		return nil
	}}
}
