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
