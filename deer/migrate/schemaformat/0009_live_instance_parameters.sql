-- Running processes now read every value they can apply without a restart on
-- each control refresh: the execution timing (poll interval, operation timeout,
-- lease TTL), the whole market_maker, grid and long_grid sections, and the
-- WashTrade quantity cap, quantity fraction and interval. An edit confined to
-- those values may keep the revision consumed by fencing; sections may not be
-- added or removed, and the leverage snapshot, schema version and WashTrade
-- mode, development flag, run and quotas still need the next revision.
-- Only the guard function is replaced; no row is rewritten.
CREATE OR REPLACE FUNCTION guard_instance_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.account_id IS DISTINCT FROM OLD.account_id OR NEW.instrument_id IS DISTINCT FROM OLD.instrument_id OR NEW.template IS DISTINCT FROM OLD.template THEN
  RAISE EXCEPTION 'instance financial and algorithm identity is immutable';
 END IF;
 IF (NEW.template_id IS DISTINCT FROM OLD.template_id OR NEW.template_revision IS DISTINCT FROM OLD.template_revision OR NEW.implementation IS DISTINCT FROM OLD.implementation OR NEW.market_data_source IS DISTINCT FROM OLD.market_data_source OR NEW.tape_policy_digest IS DISTINCT FROM OLD.tape_policy_digest OR NEW.tape_parameters_digest IS DISTINCT FROM OLD.tape_parameters_digest) AND NEW.revision <> OLD.revision + 1 THEN
  RAISE EXCEPTION 'configuration edit requires next instance revision';
 END IF;
 IF NEW.parameters IS DISTINCT FROM OLD.parameters AND NEW.revision <> OLD.revision + 1 AND NOT (
   NEW.revision = OLD.revision AND
   (NEW.parameters - ARRAY['market_maker','grid','long_grid','execution','wash_trade']) = (OLD.parameters - ARRAY['market_maker','grid','long_grid','execution','wash_trade']) AND
   jsonb_typeof(NEW.parameters->'market_maker') IS NOT DISTINCT FROM jsonb_typeof(OLD.parameters->'market_maker') AND
   jsonb_typeof(NEW.parameters->'grid') IS NOT DISTINCT FROM jsonb_typeof(OLD.parameters->'grid') AND
   jsonb_typeof(NEW.parameters->'long_grid') IS NOT DISTINCT FROM jsonb_typeof(OLD.parameters->'long_grid') AND
   CASE WHEN jsonb_typeof(NEW.parameters->'execution') = 'object' AND jsonb_typeof(OLD.parameters->'execution') = 'object'
    THEN ((NEW.parameters->'execution') - ARRAY['poll_interval_ms','operation_timeout_ms','lease_ttl_ms']) = ((OLD.parameters->'execution') - ARRAY['poll_interval_ms','operation_timeout_ms','lease_ttl_ms'])
    ELSE (NEW.parameters->'execution') IS NOT DISTINCT FROM (OLD.parameters->'execution') END AND
   CASE WHEN jsonb_typeof(NEW.parameters->'wash_trade') = 'object' AND jsonb_typeof(OLD.parameters->'wash_trade') = 'object'
    THEN ((NEW.parameters->'wash_trade') - ARRAY['quantity','quantity_fraction','interval_ms']) = ((OLD.parameters->'wash_trade') - ARRAY['quantity','quantity_fraction','interval_ms'])
    ELSE (NEW.parameters->'wash_trade') IS NOT DISTINCT FROM (OLD.parameters->'wash_trade') END) THEN
  RAISE EXCEPTION 'configuration edit requires next instance revision';
 END IF;
 IF NEW.parameters ? 'management_change' THEN
  RAISE EXCEPTION 'management audit belongs only in immutable history';
 END IF;
 IF NEW.desired_running IS DISTINCT FROM OLD.desired_running AND NEW.requested_config_version <> OLD.requested_config_version + 1 THEN
  RAISE EXCEPTION 'control edit requires next control version';
 END IF;
 RETURN NEW;
END $$;
