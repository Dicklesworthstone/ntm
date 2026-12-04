package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func newMessageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "message",
		Short: "Agent Mail messaging",
	}

	cmd.AddCommand(
		newMessageInboxCmd(),
		newMessageSendCmd(),
		newMessageReadCmd(),
		newMessageAckCmd(),
	)

	return cmd
}

func newMessageInboxCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "inbox",
		Short: "View unified inbox",
		RunE: func(cmd *cobra.Command, args []string) error {
			projectDir, agentName, err := resolveMessageCommandScope(cmd)
			if err != nil {
				return err
			}

			amClient := newAgentMailClient(projectDir)
			unified := agentmail.NewUnifiedMessenger(amClient, nil, projectDir, agentName)

			msgs, inboxErr := unified.Inbox(cmd.Context())
			if IsJSONOutput() {
				if inboxErr != nil {
					writeErr := output.WriteJSON(cmd.OutOrStdout(), map[string]any{
						"success": false, "timestamp": output.Timestamp(),
						"error": inboxErr.Error(), "messages": msgs,
					}, true)
					return errors.Join(errJSONFailure, inboxErr, writeErr)
				}
				return output.WriteJSON(cmd.OutOrStdout(), msgs, true)
			}
			if inboxErr != nil && len(msgs) == 0 {
				return inboxErr
			}

			t := output.NewTable(cmd.OutOrStdout(), "ID", "Channel", "From", "Subject", "Time")
			for _, m := range msgs {
				t.AddRow(m.ID, m.Channel, m.From, m.Subject, m.Timestamp.Format(time.Kitchen))
			}
			t.Render()
			return inboxErr
		},
	}
}

func newMessageSendCmd() *cobra.Command {
	var subject string
	cmd := &cobra.Command{
		Use:   "send <to> <body>",
		Short: "Send message",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			to := args[0]
			body := args[1]

			projectDir, agentName, err := resolveMessageCommandScope(cmd)
			if err != nil {
				return err
			}

			amClient := newAgentMailClient(projectDir)
			unified := agentmail.NewUnifiedMessenger(amClient, nil, projectDir, agentName)

			return unified.Send(cmd.Context(), to, subject, body)
		},
	}
	cmd.Flags().StringVar(&subject, "subject", "(No Subject)", "Message subject")
	return cmd
}

func newMessageReadCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "read <msg-id>",
		Short: "Read a message by ID",
		Long: `Read a message by its unified ID (e.g., "am-123").
This marks the message as read.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]

			projectDir, agentName, err := resolveMessageCommandScope(cmd)
			if err != nil {
				return err
			}

			amClient := newAgentMailClient(projectDir)
			unified := agentmail.NewUnifiedMessenger(amClient, nil, projectDir, agentName)

			msg, readErr := unified.Read(cmd.Context(), id)
			if msg == nil {
				return readErr
			}

			if IsJSONOutput() {
				if readErr != nil {
					writeErr := output.WriteJSON(cmd.OutOrStdout(), map[string]any{
						"success": false, "timestamp": output.Timestamp(),
						"error": readErr.Error(), "message": msg,
					}, true)
					return errors.Join(errJSONFailure, readErr, writeErr)
				}
				return output.WriteJSON(cmd.OutOrStdout(), msg, true)
			}

			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "ID:      %s\n", msg.ID)
			fmt.Fprintf(w, "Channel: %s\n", msg.Channel)
			if msg.From != "" {
				fmt.Fprintf(w, "From:    %s\n", msg.From)
			}
			if msg.Subject != "" {
				fmt.Fprintf(w, "Subject: %s\n", msg.Subject)
			}
			if !msg.Timestamp.IsZero() {
				fmt.Fprintf(w, "Time:    %s\n", msg.Timestamp.Format(time.RFC3339))
			}
			if msg.Body != "" {
				fmt.Fprintf(w, "\n%s\n", msg.Body)
			}
			return readErr
		},
	}
}

func newMessageAckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ack <msg-id>",
		Short: "Acknowledge a message by ID",
		Long: `Acknowledge a message by its unified ID (e.g., "am-123").
This marks the message as both read and acknowledged.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]

			projectDir, agentName, err := resolveMessageCommandScope(cmd)
			if err != nil {
				return err
			}

			amClient := newAgentMailClient(projectDir)
			unified := agentmail.NewUnifiedMessenger(amClient, nil, projectDir, agentName)

			if err := unified.Ack(cmd.Context(), id); err != nil {
				return err
			}

			fmt.Printf("Message %s acknowledged.\n", id)
			return nil
		},
	}
}

func resolveMessageCommandScope(cmd *cobra.Command) (string, string, error) {
	if cmd == nil || cmd.Context() == nil {
		return "", "", fmt.Errorf("message command requires a command context")
	}
	ctx := cmd.Context()
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("message command canceled: %w", err)
	}
	session, err := tmux.GetCurrentSessionContext(ctx)
	if err != nil {
		return "", "", fmt.Errorf("getting current tmux session: %w", err)
	}
	return resolveMessageScope(ctx, session)
}

func resolveMessageScope(ctx context.Context, session string) (string, string, error) {
	session = strings.TrimSpace(session)
	if session != "" {
		resolved, err := normalizeProjectScopedSessionName(ctx, session, !IsJSONOutput())
		if err != nil {
			return "", "", err
		}
		session = resolved
	}

	projectDir := ""
	var err error
	if session != "" {
		projectDir, err = resolveExplicitProjectDirForSessionContext(ctx, session)
		if err != nil {
			return "", "", err
		}
		projectDir = refineAgentMailProjectKey(session, projectDir)
	} else {
		projectDir = GetProjectRoot()
	}
	if projectDir == "" {
		return "", "", fmt.Errorf("getting project root failed")
	}

	if session == "" {
		session = defaultProjectScopedSession(projectDir)
	}
	projectDir = refineAgentMailProjectKey(session, projectDir)

	if agentName := resolveSessionPaneAgentName(ctx, session, projectDir); agentName != "" {
		return projectDir, agentName, nil
	}
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("resolving message identity: %w", err)
	}

	agentName := fmt.Sprintf("ntm_%s", session)
	if info, err := agentmail.LoadBestSessionAgent(session, projectDir); err == nil && info != nil && strings.TrimSpace(info.AgentName) != "" {
		agentName = info.AgentName
	}
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("resolving message identity: %w", err)
	}

	return projectDir, agentName, nil
}
