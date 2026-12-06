package community

import (
	"strings"
	"testing"
	"time"

	"github.com/CRACKRAMMER/Inkbranch/internal/state"
	"github.com/google/uuid"
)

func TestCommentSanitizationAndTree(t *testing.T) {
	htmlOut, err := RenderCommentMarkdown(`Hello **Inkbranch**! <script>alert(1)</script> [Site](https://blog.crackrammer.com)`)
	if err != nil {
		t.Fatalf("RenderCommentMarkdown: %v", err)
	}
	if strings.Contains(htmlOut, "<script") {
		t.Fatalf("expected script tag stripped, got: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "nofollow") || !strings.Contains(htmlOut, "noopener") {
		t.Fatalf("expected nofollow and noopener on link, got: %s", htmlOut)
	}

	rootID := uuid.New()
	childID := uuid.New()
	grandChildID := uuid.New()
	now := time.Now().UTC()
	tree := BuildCommentTree([]state.CommentRecord{
		{ID: rootID, AuthorName: "Alice", AuthorEmailHash: EmailHash("Alice@Example.com "), BodyHTML: "<p>Root</p>", Status: "approved", CreatedAt: now},
		{ID: childID, ParentID: &rootID, AuthorName: "Bob", IsAdmin: true, BodyHTML: "<p>Reply</p>", Status: "approved", CreatedAt: now.Add(time.Minute)},
		{ID: grandChildID, ParentID: &childID, AuthorName: "Carol", BodyHTML: "<p>Nested</p>", Status: "approved", CreatedAt: now.Add(2 * time.Minute)},
	})
	if len(tree) != 1 || len(tree[0].Replies) != 2 {
		t.Fatalf("expected 1 root with 2 flattened replies, got %+v", tree)
	}
	if !tree[0].Replies[0].IsAuthor {
		t.Fatalf("expected IsAuthor flag preserved on admin reply")
	}
}

func TestValidatePublicURL(t *testing.T) {
	for _, blocked := range []string{
		"http://127.0.0.1:8080/hook",
		"http://localhost:3000/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1/internal",
		"ftp://example.com/file",
		"javascript:alert(1)",
	} {
		if _, err := ValidatePublicURL(blocked, false); err == nil {
			t.Fatalf("expected %q to be rejected", blocked)
		}
	}
	if u, err := ValidatePublicURL("http://127.0.0.1:8080/hook", true); err != nil || u.Host != "127.0.0.1:8080" {
		t.Fatalf("expected allowPrivate=true to permit loopback, got u=%v err=%v", u, err)
	}
	if u, err := ValidatePublicURL("https://example.com/blog", false); err != nil || u.Host != "example.com" {
		t.Fatalf("expected valid public URL, got u=%v err=%v", u, err)
	}
}
