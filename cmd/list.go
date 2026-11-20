package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

const historyLivesURL = "https://pocketapi.48.cn/im/api/v1/chatroom/msg/list/aim/type"

var listLimit int

type historyLivesReq struct {
	ExtMsgType string `json:"extMsgType"`
	RoomID     string `json:"roomId"`
	OwnerID    string `json:"ownerId"`
	NextTime   int64  `json:"nextTime"`
}

type pocketResp[T any] struct {
	Status  int    `json:"status"`
	Success bool   `json:"success"`
	Message string `json:"message"`
	Content T      `json:"content"`
}

type historyLivesContent struct {
	Message  []historyLiveMessage `json:"message"`
	NextTime int64                `json:"nextTime"`
}

type historyLiveMessage struct {
	MsgidClient string `json:"msgidClient"`
	MsgTime     int64  `json:"msgTime"`
	MsgType     string `json:"msgType"`
	Bodys       string `json:"bodys"`
	ExtInfo     string `json:"extInfo"`
	Privacy     bool   `json:"privacy"`
}

type historyLiveExtInfo struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	User  struct {
		UserID   int    `json:"userId"`
		Nickname string `json:"nickname"`
		Avatar   string `json:"avatar"`
	} `json:"user"`
}

type historyLive struct {
	ID       string
	Title    string
	Nickname string
	Time     time.Time
}

var listCmd = &cobra.Command{
	Use:   "list [--limit <num>] <ownerid>",
	Short: "List recent live records for an owner",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if listLimit < 0 {
			return fmt.Errorf("--limit must be non-negative")
		}

		lives, err := fetchHistoryLives(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if listLimit < len(lives) {
			lives = lives[:listLimit]
		}
		return printHistoryLives(cmd.OutOrStdout(), lives)
	},
}

func init() {
	rootCmd.AddCommand(listCmd)
	listCmd.Flags().IntVar(&listLimit, "limit", 10, "maximum number of live records to print")
}

func fetchHistoryLives(ctx context.Context, ownerID string) ([]historyLive, error) {
	token, pa, err := pocketCredentials()
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(historyLivesReq{
		ExtMsgType: "USER_LIVE",
		RoomID:     "",
		OwnerID:    ownerID,
		NextTime:   0,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, historyLivesURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	setPocketHeaders(req, token, pa)

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list history lives: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list history lives failed: status %d", resp.StatusCode)
	}

	var pocketResp pocketResp[historyLivesContent]
	if err := json.NewDecoder(resp.Body).Decode(&pocketResp); err != nil {
		return nil, fmt.Errorf("decode history lives response: %w", err)
	}
	if !pocketResp.Success {
		return nil, fmt.Errorf("list history lives failed with code %d, message: %s", pocketResp.Status, pocketResp.Message)
	}

	lives := make([]historyLive, 0, len(pocketResp.Content.Message))
	for _, message := range pocketResp.Content.Message {
		live, err := formatHistoryLive(message)
		if err != nil {
			return nil, err
		}
		lives = append(lives, live)
	}
	return lives, nil
}

func formatHistoryLive(message historyLiveMessage) (historyLive, error) {
	var extInfo historyLiveExtInfo
	if err := json.Unmarshal([]byte(message.ExtInfo), &extInfo); err != nil {
		return historyLive{}, fmt.Errorf("decode extInfo for message %s: %w", message.MsgidClient, err)
	}
	liveID := strconv.FormatInt(extInfo.ID, 10)
	if liveID == "0" {
		liveID = message.MsgidClient
	}
	return historyLive{
		ID:       liveID,
		Title:    extInfo.Title,
		Nickname: extInfo.User.Nickname,
		Time:     time.UnixMilli(message.MsgTime),
	}, nil
}

func printHistoryLives(out io.Writer, lives []historyLive) error {
	cst, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return err
	}

	writer := table.NewWriter()
	writer.SetOutputMirror(out)
	writer.SetStyle(table.StyleLight)
	writer.Style().Format.Header = text.FormatDefault
	writer.AppendHeader(table.Row{"No.", "Title", "Name", "Time", "Live ID"})
	for i, live := range lives {
		writer.AppendRow(table.Row{
			i + 1,
			live.Title,
			live.Nickname,
			live.Time.In(cst).Format("2006-01-02 15:04:05"),
			live.ID,
		})
	}
	writer.Render()
	return nil
}

func pocketCredentials() (string, string, error) {
	token := os.Getenv("POCKET_TOKEN")
	pa := os.Getenv("POCKET_PA")
	if token == "" || pa == "" {
		return "", "", fmt.Errorf("POCKET_TOKEN and POCKET_PA must both be set")
	}
	return token, pa, nil
}

func setPocketHeaders(req *http.Request, token string, pa string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("token", token)
	req.Header.Set("pa", pa)
	req.Header.Set("User-Agent", "PocketFans201807/7.1.33 (iPhone; iOS 18.5; Scale/3.00)")
	req.Header.Set("appInfo", `{"vendor":"apple","deviceId":"00000000-0000-0000-0000-000000000000","appVersion":"7.1.22","appBuild":"25012101","osVersion":"17.1.1","osType":"ios","deviceName":"iPhone 12 mini","os":"ios"}`)
}
