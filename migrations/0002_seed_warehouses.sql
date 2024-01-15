INSERT INTO warehouses (code, name, city, country) VALUES
    ('AMS1', 'Amsterdam 1', 'Amsterdam', 'NL'),
    ('LEJ1', 'Leipzig 1', 'Leipzig', 'DE')
ON CONFLICT (code) DO NOTHING;
