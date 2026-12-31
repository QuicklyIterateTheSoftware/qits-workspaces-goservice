-- sqlc-only overlay for Release 1 of qits-5398: workspace.target_id is neither read nor
-- written in Release 1, and V0068 drops the column in Release 2 once Release 1 is live.
alter table workspace drop column target_id;
