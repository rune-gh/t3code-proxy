import { useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { Collapsible } from '@/components/ui/Collapsible';
import {
  getPayloadRuleValidationError,
  hasPayloadParamValidationErrors,
} from '@/hooks/useVisualConfig';
import type { PayloadFilterRule, PayloadRule } from '@/types/visualConfig';
import type { ConfigSectionProps } from '../../types';
import { SettingsSection } from '../SettingsSection';
import { FieldAnchor, FieldStack } from '../fields/FieldPrimitives';
import { PayloadFilterRulesEditor } from '../blocks/PayloadFilterRulesEditor';
import { PayloadRulesEditor } from '../blocks/PayloadRulesEditor';

const hasRuleErrors = (rules: PayloadRule[]) =>
  hasPayloadParamValidationErrors(rules) ||
  rules.some((rule) => getPayloadRuleValidationError(rule) !== undefined);

/** Payload rules: default, raw default, override, raw override and filter rule groups. */
export function SectionPayload({ values, disabled, onChange }: ConfigSectionProps) {
  const { t } = useTranslation();

  const handlePayloadDefaultRulesChange = useCallback(
    (payloadDefaultRules: PayloadRule[]) => onChange({ payloadDefaultRules }),
    [onChange]
  );
  const handlePayloadDefaultRawRulesChange = useCallback(
    (payloadDefaultRawRules: PayloadRule[]) => onChange({ payloadDefaultRawRules }),
    [onChange]
  );
  const handlePayloadOverrideRulesChange = useCallback(
    (payloadOverrideRules: PayloadRule[]) => onChange({ payloadOverrideRules }),
    [onChange]
  );
  const handlePayloadOverrideRawRulesChange = useCallback(
    (payloadOverrideRawRules: PayloadRule[]) => onChange({ payloadOverrideRawRules }),
    [onChange]
  );
  const handlePayloadFilterRulesChange = useCallback(
    (payloadFilterRules: PayloadFilterRule[]) => onChange({ payloadFilterRules }),
    [onChange]
  );

  return (
    <SettingsSection id="payload">
      <FieldStack>
        <FieldAnchor fieldId="payloadDefaultRules">
          <Collapsible
            label={t('config_management.visual.sections.payload.default_rules')}
            hint={t('config_management.visual.sections.payload.default_rules_desc')}
            forceOpen={hasRuleErrors(values.payloadDefaultRules)}
          >
            <PayloadRulesEditor
              value={values.payloadDefaultRules}
              disabled={disabled}
              onChange={handlePayloadDefaultRulesChange}
            />
          </Collapsible>
        </FieldAnchor>

        <FieldAnchor fieldId="payloadDefaultRawRules">
          <Collapsible
            label={t('config_management.visual.sections.payload.default_raw_rules')}
            hint={t('config_management.visual.sections.payload.default_raw_rules_desc')}
            forceOpen={hasRuleErrors(values.payloadDefaultRawRules)}
          >
            <PayloadRulesEditor
              value={values.payloadDefaultRawRules}
              disabled={disabled}
              rawJsonValues
              onChange={handlePayloadDefaultRawRulesChange}
            />
          </Collapsible>
        </FieldAnchor>

        <FieldAnchor fieldId="payloadOverrideRules">
          <Collapsible
            label={t('config_management.visual.sections.payload.override_rules')}
            hint={t('config_management.visual.sections.payload.override_rules_desc')}
            forceOpen={hasRuleErrors(values.payloadOverrideRules)}
          >
            <PayloadRulesEditor
              value={values.payloadOverrideRules}
              disabled={disabled}
              protocolFirst
              onChange={handlePayloadOverrideRulesChange}
            />
          </Collapsible>
        </FieldAnchor>

        <FieldAnchor fieldId="payloadOverrideRawRules">
          <Collapsible
            label={t('config_management.visual.sections.payload.override_raw_rules')}
            hint={t('config_management.visual.sections.payload.override_raw_rules_desc')}
            forceOpen={hasRuleErrors(values.payloadOverrideRawRules)}
          >
            <PayloadRulesEditor
              value={values.payloadOverrideRawRules}
              disabled={disabled}
              protocolFirst
              rawJsonValues
              onChange={handlePayloadOverrideRawRulesChange}
            />
          </Collapsible>
        </FieldAnchor>

        <FieldAnchor fieldId="payloadFilterRules">
          <Collapsible
            label={t('config_management.visual.sections.payload.filter_rules')}
            hint={t('config_management.visual.sections.payload.filter_rules_desc')}
            forceOpen={values.payloadFilterRules.some((rule) =>
              getPayloadRuleValidationError(rule)
            )}
          >
            <PayloadFilterRulesEditor
              value={values.payloadFilterRules}
              disabled={disabled}
              onChange={handlePayloadFilterRulesChange}
            />
          </Collapsible>
        </FieldAnchor>
      </FieldStack>
    </SettingsSection>
  );
}
