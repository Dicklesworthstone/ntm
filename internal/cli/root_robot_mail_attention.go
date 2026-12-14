package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func validateRobotAttentionMailFlags(cmd *cobra.Command, command string) error {
	if cmd == nil || !cmd.Flags().Changed("attention-mail-to") {
		return nil
	}
	recipient, err := cmd.Flags().GetString("attention-mail-to")
	if err != nil {
		return err
	}
	if strings.TrimSpace(recipient) == "" {
		return errors.New("--attention-mail-to requires a non-empty Agent Mail recipient")
	}
	switch command {
	case "robot-attention":
		return nil
	case "robot-wait":
		condition, err := cmd.Flags().GetString("wait-until")
		if err != nil {
			return err
		}
		// --condition binds to the same value as --wait-until. Mixed waits
		// may still observe mail, but pane-only waits do not read the feed.
		for _, part := range strings.Split(condition, ",") {
			switch strings.TrimSpace(part) {
			case robot.WaitConditionAttention, robot.WaitConditionActionRequired,
				robot.WaitConditionMailPending, robot.WaitConditionMailAckRequired,
				robot.WaitConditionContextHot, robot.WaitConditionReservationConflict,
				robot.WaitConditionFileConflict, robot.WaitConditionSessionChanged, robot.WaitConditionPaneChanged:
				return nil
			}
		}
		return errors.New("--attention-mail-to requires an attention-feed --wait-until condition, such as mail_pending")
	default:
		return errors.New("--attention-mail-to is only supported with --robot-attention or --robot-wait")
	}
}

// robotAttentionMailOptions is shared by both dispatch paths. An absent flag
// leaves their existing behavior intact and performs no inbox or project read.
func robotAttentionMailOptions(cmd *cobra.Command, session string) (string, robot.AttentionMailRefresher) {
	if cmd == nil || !cmd.Flags().Changed("attention-mail-to") {
		return "", nil
	}
	recipient, _ := cmd.Flags().GetString("attention-mail-to")
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return "", nil // Rejected by validation before dispatch.
	}
	poller := &robotAttentionMailPoller{
		commandContext: cmd.Context(), session: session, recipient: recipient, configPath: cfgFile,
		getPanes: tmux.GetPanesContext, panePath: robot.PaneCurrentPathContext,
		projectRoot: GetProjectRoot, refreshInbox: robot.RefreshMailRecipientAttention, now: time.Now,
	}
	return recipient, poller.refresh
}

// Each wait calls its own poller serially. Resolve the project lazily under the
// wait's first bounded callback, then retain that verified scope for its life.
type robotAttentionMailPoller struct {
	commandContext context.Context
	session        string
	recipient      string
	configPath     string
	project        string
	lastSuccess    time.Time
	getPanes       func(context.Context, string) ([]tmux.Pane, error)
	panePath       func(context.Context, string) (string, error)
	projectRoot    func() string
	refreshInbox   func(context.Context, *robot.AttentionFeed, string, string, string) error
	now            func() time.Time
}

func (p *robotAttentionMailPoller) refresh(ctx context.Context, feed *robot.AttentionFeed) (string, error) {
	if ctx == nil || feed == nil {
		return "", errors.New("recipient mail observation requires a context and attention feed")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.commandContext != nil {
		if err := p.commandContext.Err(); err != nil {
			return "", err
		}
		// Attention's loop supplies its timeout context; the command also
		// needs to cancel a live inbox request when its caller goes away.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(p.commandContext, cancel)
		defer stop()
		defer cancel()
	}
	if p.project == "" {
		var project string
		if p.session != "" {
			panes, err := p.getPanes(ctx, p.session)
			if err != nil {
				return "", fmt.Errorf("resolve recipient mail session: %w", err)
			}
			project, err = robot.ResolveLiveSessionProjectContext(ctx, p.session, panes, p.panePath)
			if err != nil {
				return "", err
			}
		} else {
			project = p.projectRoot()
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !filepath.IsAbs(project) {
			return "", errors.New("recipient mail requires an absolute project directory")
		}
		project = state.CanonicalAttentionProject(project)
		info, err := os.Stat(project)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("recipient mail project %q is not an available directory", project)
		}
		p.project = project
	}
	if !p.lastSuccess.IsZero() && p.now().Before(p.lastSuccess.Add(time.Second)) {
		return p.project, nil
	}
	if err := p.refreshInbox(ctx, feed, p.project, p.recipient, p.configPath); err != nil {
		return p.project, err
	}
	if err := ctx.Err(); err != nil {
		return p.project, err
	}
	p.lastSuccess = p.now()
	return p.project, nil
}
