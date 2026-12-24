-- Create index "order_crm_contact_id" to table: "orders"
CREATE INDEX "order_crm_contact_id" ON "orders" ("crm_contact_id") WHERE (crm_contact_id IS NOT NULL);
