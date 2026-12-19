package services

import (
	"context"
	"fmt"
	"net/url"
)

func (d *Dispatcher) sheetsMetadata(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if ranges, ok := args["ranges"].([]any); ok && len(ranges) > 0 {
		for _, value := range ranges {
			if text, ok := value.(string); ok {
				query.Add("ranges", text)
			}
		}
	}
	if boolArg(args, "full", false) || boolArg(args, "include_grid_data", false) {
		query.Set("includeGridData", "true")
	}
	queryString(query, "fields", stringArg(args, "fields", ""))
	return d.getAt(ctx, "https://sheets.googleapis.com", "/v4/spreadsheets/"+id, query)
}

func (d *Dispatcher) sheetsRead(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	rangeName := stringArg(args, "range_", stringArg(args, "range", ""))
	if rangeName == "" {
		return nil, fmt.Errorf("range_ is required")
	}
	query := url.Values{}
	queryString(query, "majorDimension", stringArg(args, "major_dimension", "ROWS"))
	queryString(query, "valueRenderOption", stringArg(args, "value_render_option", ""))
	queryString(query, "dateTimeRenderOption", stringArg(args, "date_time_render_option", ""))
	return d.getAt(ctx, "https://sheets.googleapis.com", "/v4/spreadsheets/"+id+"/values/"+url.PathEscape(rangeName), query)
}

func (d *Dispatcher) sheetsConditionalFormats(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	// Conditional formats are spreadsheet metadata. Request only the sheet
	// properties and rules instead of includeGridData, which can expand a
	// large workbook into an unbounded response and exhaust an MCP session.
	return d.getAt(ctx, "https://sheets.googleapis.com", "/v4/spreadsheets/"+id, url.Values{
		"fields": {"sheets(properties(sheetId,title),conditionalFormats)"},
	})
}
