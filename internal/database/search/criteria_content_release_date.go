package search

import (
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"gorm.io/gen/field"
)

func ContentReleaseDateCriteria(dateRange model.DateRange) query.Criteria {
	return query.DaoCriteria{
		Conditions: func(ctx query.DBContext) ([]field.Expr, error) {
			return dateRangeConditions(ctx.Query().Content.ReleaseDate, dateRange), nil
		},
	}
}

// ContentReleaseYearWindowCriteria matches full dates first. Catalog entries
// with only a year can participate without inventing a month or day.
func ContentReleaseYearWindowCriteria(year model.Year, delta int) query.Criteria {
	window := model.NewDateRangeFromYearWindow(year, delta)
	return query.DaoCriteria{
		Conditions: func(ctx query.DBContext) ([]field.Expr, error) {
			c := ctx.Query().Content
			byDate := field.And(dateRangeConditions(c.ReleaseDate, window)...)
			byYear := c.ReleaseYear.Between(uint16(window.Start().Year), uint16(window.End().Year))
			return []field.Expr{field.Or(byDate, field.And(c.ReleaseDate.IsNull(), byYear))}, nil
		},
	}
}

func ContentReleaseDateCriteriaString(dateRange string) query.Criteria {
	return query.DaoCriteria{
		Conditions: func(ctx query.DBContext) ([]field.Expr, error) {
			return dateRangeConditionsStr(ctx.Query().Content.ReleaseDate, dateRange)
		},
	}
}

func dateRangeConditions(target field.Time, dateRange model.DateRange) []field.Expr {
	return []field.Expr{
		target.Gte(dateRange.StartTime()),
		target.Lt(dateRange.EndTime()),
	}
}

func dateRangeConditionsStr(target field.Time, strDateRange string) ([]field.Expr, error) {
	dateRange, dateRangeErr := model.NewDateRangeFromString(strDateRange)
	if dateRangeErr != nil {
		return nil, dateRangeErr
	}

	return dateRangeConditions(target, dateRange), nil
}
