package config

import "testing"

func TestParseExistingPosts(t *testing.T) {
	first := `{"telegram_channel_id":-100123,"telegram_message_id":81,"vk_group_id":123,"vk_post_id":128}`
	second := `{"telegram_channel_id":-100123,"telegram_message_id":82,"vk_group_id":123,"vk_post_id":129}`
	otherGroup := `{"telegram_channel_id":-100123,"telegram_message_id":81,"vk_group_id":456,"vk_post_id":128}`
	duplicateTarget := `{"telegram_channel_id":-100987,"telegram_message_id":98,"vk_group_id":123,"vk_post_id":128}`
	cases := []struct {
		value string
		count int
		bad   bool
	}{
		{value: "[" + first + "," + second + "," + otherGroup + "]", count: 3},
		{value: "[" + first + "," + first + "]", bad: true},
		{value: "[" + first + "," + duplicateTarget + "]", bad: true},
		{value: "[{}]", bad: true},
	}

	for _, tc := range cases {
		posts, err := parseExistingPosts(tc.value)

		if (err != nil) != tc.bad || len(posts) != tc.count {
			t.Errorf("parseExistingPosts(%s) returned %v, %v", tc.value, posts, err)
		}
	}
}
