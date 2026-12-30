package block_field_suggestions // nolint:revive

import (
	"reflect"
	"testing"
)

func TestProcessBody(t *testing.T) {
	type args struct {
		payload map[string]any
	}
	tests := []struct {
		name string
		args args
		want map[string]any
	}{
		{
			name: "nothing happens when not expected format",
			args: args{
				payload: map[string]any{
					"hi": "bye",
				},
			},
			want: map[string]any{
				"hi": "bye",
			},
		},
		{
			name: "processes errors payload",
			args: args{
				payload: map[string]any{
					"errors": []map[string]any{
						{
							"message": "hello",
						},
					},
				},
			},
			want: map[string]any{
				"errors": []map[string]any{
					{
						"message": "hello",
					},
				},
			},
		},
		{
			name: "can handle unexpected types",
			args: args{
				payload: map[string]any{
					"errors": []map[string]any{
						{
							"message": 1,
						},
					},
				},
			},
			want: map[string]any{
				"errors": []map[string]any{
					{
						"message": 1,
					},
				},
			},
		},
		{
			name: "Replaces suggestions when found at start of message",
			args: args{
				payload: map[string]any{
					"errors": []map[string]any{
						{
							"message": "Did you mean 'foobar'?",
						},
					},
				},
			},
			want: map[string]any{
				"errors": []map[string]any{
					{
						"message": "[redacted]",
					},
				},
			},
		},
		{
			name: "Replaces suggestions when embedded mid-message (common gqlparser format)",
			args: args{
				payload: map[string]any{
					"errors": []map[string]any{
						{
							"message": `Cannot query field "hell" on type "Query". Did you mean "hello"?`,
						},
					},
				},
			},
			want: map[string]any{
				"errors": []map[string]any{
					{
						"message": "[redacted]",
					},
				},
			},
		},
		{
			name: "Doesn't affect any other fields",
			args: args{
				payload: map[string]any{
					"data": map[string]any{
						"foo":     "bar",
						"boolean": 1,
					},
					"errors": []map[string]any{
						{
							"message":   "Did you mean 'foobar'?",
							"something": "else",
						},
						{
							"without": "message",
						},
					},
				},
			},
			want: map[string]any{
				"data": map[string]any{
					"foo":     "bar",
					"boolean": 1,
				},
				"errors": []map[string]any{
					{
						"message":   "[redacted]",
						"something": "else",
					},
					{
						"without": "message",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBlockFieldSuggestionsHandler(Config{
				Enabled: true,
				Mask:    "[redacted]",
			})

			if got := b.ProcessBody(tt.args.payload); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ProcessBody() = %v, want %v", got, tt.want)
			}
		})
	}
}
