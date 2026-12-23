package gqlmodel

import (
	"context"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

func TestContentAttributesSelected(t *testing.T) {
	for query, want := range map[string]bool{
		`{search{items{infoHash content{title collections{type source id}} torrent{name}}}}`: false,
		`{search{totalCount items{infoHash}}}`:                                               false,
		`{search{a:items{content{externalLinks{url}}} b:items{content{title}}}}`:             true,
		`{search{releases:items{title:content{ids:attributes{key value}}}}}`:                 true,
		`{search{...Page}} fragment Page on Result{items{...on Item{content{...Title}}}}
			fragment Title on Content{title externalLinks{url}}`: true,
		`query($links:Boolean!){search{items{content{title externalLinks@include(if:$links){url}}}}}`: false,
	} {
		doc, err := parser.ParseQuery(&ast.Source{Input: query})
		require.NoError(t, err)
		field := doc.Operations[0].SelectionSet[0].(*ast.Field)
		ctx := graphql.WithOperationContext(context.Background(), &graphql.OperationContext{
			Doc: doc, Variables: map[string]any{"links": false},
		})
		ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{
			Field: graphql.CollectedField{Field: field, Selections: field.SelectionSet},
		})
		require.Equal(t, want, contentAttributesSelected(ctx), query)
	}
	require.True(t, contentAttributesSelected(context.Background()))
}
