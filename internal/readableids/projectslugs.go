package readableids

import (
	"context"
	"log/slog"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// LogProjectSlugs logs once whether the technical project ids can be dropped (qits-5404); the release that
// drops them removes it. It fails nothing: run it beside the start.
func LogProjectSlugs(ctx context.Context, pool *db.Pool, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := store.New(pool).CountWithoutProjectSlug(ctx)
	if err != nil {
		log.Warn("the agents and waits without their project's slug could not be counted", "error", err)
		return
	}
	level, said := slog.LevelInfo, "every living agent and open wait names its project by the slug"
	if c.Agents != 0 || c.Waits != 0 || !c.UniqueNames {
		level, said = slog.LevelWarn, "the technical project ids are still needed: an agent or a wait lacks its project's slug, or the unique index on the slug is missing"
	}
	log.Log(ctx, level, said, "agentsWithoutSlug", c.Agents, "waitsWithoutSlug", c.Waits, "uniqueIndexOnSlug", c.UniqueNames)
}
