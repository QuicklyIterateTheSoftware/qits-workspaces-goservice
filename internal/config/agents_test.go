package config

import (
	"testing"
	"time"
)

func TestTheUnheardMessageSetting(t *testing.T) {
	if a, err := loadAgents(); err != nil || a.UnheardAfter != 5*time.Minute {
		t.Fatalf("%v %v", a.UnheardAfter, err)
	}
	t.Setenv("QITS_WORKSPACES_AGENT_UNHEARD_AFTER", "PT7M")
	if a, err := loadAgents(); err != nil || a.UnheardAfter != 7*time.Minute {
		t.Fatalf("%v %v", a.UnheardAfter, err)
	}
}

func TestWorkersCanBeCreatedUntilTheyAreTurnedOff(t *testing.T) {
	if a, err := loadAgents(); err != nil || !a.Workers {
		t.Fatalf("%+v %v", a, err)
	}
	t.Setenv("QITS_WORKSPACES_WORKERS_ENABLED", "false")
	if a, err := loadAgents(); err != nil || a.Workers {
		t.Fatalf("%+v %v", a, err)
	}
}

func TestTheGoalSettings(t *testing.T) {
	if a, err := loadAgents(); err != nil || !a.Goals || a.GoalSettle != 10*time.Second || a.GoalQuiet != 5*time.Minute || a.CompactBeforeTurn {
		t.Fatalf("%+v %v", a, err)
	}
	t.Setenv("QITS_WORKSPACES_AGENT_GOALS", "false")
	t.Setenv("QITS_WORKSPACES_AGENT_GOAL_SETTLE", "PT30S")
	if a, err := loadAgents(); err != nil || a.Goals || a.GoalSettle != 30*time.Second {
		t.Fatalf("%+v %v", a, err)
	}
	t.Setenv("QITS_WORKSPACES_AGENT_GOALS", "no")
	if _, err := loadAgents(); err == nil {
		t.Fatal("a setting that is neither true nor false is taken")
	}
}
