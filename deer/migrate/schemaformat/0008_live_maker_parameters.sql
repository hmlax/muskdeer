-- Running processes read the four market-maker algorithm parameters (depth,
-- quantity_fraction, replacement_fraction, bridge_slots) on every control
-- refresh, so an edit that changes only them may keep the revision consumed by
-- fencing. Any other configuration change, or a maker edit together with one,
-- still advances the revision exactly once. No row is rewritten.
CREATE OR REPLACE FUNCTION guard_instance_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.account_id IS DISTINCT FROM OLD.account_id OR NEW.instrument_id IS DISTINCT FROM OLD.instrument_id OR NEW.template IS DISTINCT FROM OLD.template THEN
  RAISE EXCEPTION 'instance financial and algorithm identity is immutable';
 END IF;
 IF (NEW.template_id IS DISTINCT FROM OLD.template_id OR NEW.template_revision IS DISTINCT FROM OLD.template_revision OR NEW.implementation IS DISTINCT FROM OLD.implementation OR NEW.market_data_source IS DISTINCT FROM OLD.market_data_source OR NEW.tape_policy_digest IS DISTINCT FROM OLD.tape_policy_digest OR NEW.tape_parameters_digest IS DISTINCT FROM OLD.tape_parameters_digest) AND NEW.revision <> OLD.revision + 1 THEN
  RAISE EXCEPTION 'configuration edit requires next instance revision';
 END IF;
 IF NEW.parameters IS DISTINCT FROM OLD.parameters AND NEW.revision <> OLD.revision + 1 AND NOT (
   NEW.revision = OLD.revision AND NEW.template = 'market_maker' AND
   jsonb_typeof(OLD.parameters->'market_maker') = 'object' AND jsonb_typeof(NEW.parameters->'market_maker') = 'object' AND
   (NEW.parameters - 'market_maker') = (OLD.parameters - 'market_maker')) THEN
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
