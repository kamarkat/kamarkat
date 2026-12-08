Your thinking is directionally right, and I would make one important architectural correction:

**Make dbt Core and Cube Core a Kamarkat-managed platform capability, while keeping Waypoint’s business ontology as the source of business semantics.**

That is a cleaner separation of responsibilities than treating analytics as something implemented inside Waypoint itself. Kamarkat provides the reusable analytics infrastructure; Waypoint supplies a governed business model that the infrastructure can execute.

The distinction I would preserve is that **the ontology is not simply another database connector**. It is the source from which Waypoint derives the analytics model that Cube serves.

## **Why this is an established architectural direction**

This follows the modern composable analytics architecture:

1. **Data platform:** stores data and performs analytical computation.
2. **Transformation layer:** prepares trustworthy analytical models.
3. **Semantic layer:** defines and serves governed metrics and dimensions.
4. **Consumption layer:** BI, embedded analytics, APIs and AI agents.

The separation between dbt transformations and Cube semantic serving is deliberate. Cube describes itself as a standalone semantic layer that sits above analytical data sources, reads modeled data and serves multiple consumers through APIs. Its open-source core is headless, so Waypoint can build its own analytics experience rather than adopting Cube's UI.&#x20;

[image](https://www.google.com/s2/favicons?domain=https://github.com\&sz=32)

GitHub+2



That is a good fit for Kamarkat: it can provide the infrastructure capability without owning the business meaning of every customer's data.

## **The important correction: ontology is not a warehouse connector**

I would model the relationship like this:

**Waypoint — business intelligence authority**

Business ontology, entities, relationships, metric definitions, dimensions, business rules and authorization through ADR-074.

**Waypoint analytics model provider**

Generates versioned dbt transformation projects and Cube semantic models from the Business Definition.

**Kamarkat — managed analytics capability**

**dbt Core**

Transformation, tests, incremental models, lineage

**Cube Core**

Semantic serving, metrics, dimensions, joins, query APIs

Platform-managed deployment, lifecycle, scaling, credentials and observability.

**Analytical data sources**

Kamarkat-managed PostgreSQL analytics database today; Trino/lakehouse and other supported analytical engines as future backends.

**Consumers**

Waypoint Builder charts and dashboards · Waypoint agents via governed analytics tools · Other authorized BI and embedded applications.

The distinction is:

- PostgreSQL, Snowflake, Databricks and Trino are data sources or query engines.
- dbt transforms data in those systems.
- Cube connects to those systems and provides the semantic serving interface.
- Waypoint's ontology provides the business-specific definitions from which the dbt and Cube models are generated.

So I would not describe the ontology as a Cube data connector in the same sense as Snowflake. I would describe it as a **first-class semantic model provider or model-generation integration**.

## **What belongs to Kamarkat versus Waypoint?**

| Responsibility                               | Owner                |
| -------------------------------------------- | -------------------- |
| Provision and operate dbt Core               | Kamarkat             |
| Provision and operate Cube Core              | Kamarkat             |
| Analytics database and infrastructure        | Kamarkat             |
| Runtime lifecycle, scaling and observability | Kamarkat             |
| Business ontology and metric meaning         | Waypoint             |
| Generate dbt and Cube models from ontology   | Waypoint integration |
| Business authorization decisions             | Waypoint Authorizer  |
| Customer analytics experience                | Waypoint Builder     |
| Agent-facing business analytics tools        | Waypoint             |

This boundary is important. Kamarkat should not become a second business ontology or authorization authority.

## **Four architectural rules I would establish**

**1. One semantic authority.**

The Business Definition remains authoritative for business concepts and metrics. Cube is the execution and serving representation of those definitions, not a second place where users independently redefine the same metrics.

For example, a business-defined `customer_retention_rate` should generate its Cube measure. A user should not have to maintain a separate, potentially conflicting Cube definition.

**2. Release-bound model generation.**

Generate the dbt project and Cube model from the same immutable Business Definition release.

That gives you a coherent version relationship:

- Business Definition release
- dbt project digest
- Cube model digest
- Analytics data watermark
- Evaluation or experiment evidence

This also fits your existing release and evidence lineage approach.

**3. One governed query path.**

Waypoint should call Cube through its own governed business-data service. The Authorizer determines whether the subject can access the business data; the signed security context is enforced in the Cube query path.

Do not mistake Cube's model-repository or application-context separation for tenant authorization. The actual query must enforce tenant and subject restrictions. The same rule applies to refresh jobs and preaggregations.&#x20;

[image](https://www.google.com/s2/favicons?domain=https://cube.dev\&sz=32)

Cube+1



**4. Keep transformation and semantic serving separate.**

dbt owns durable transformations, tests and data lineage. Cube owns query-time measures, dimensions, joins, access-aware semantic queries and serving APIs.

Do not build a custom analytics compiler in Waypoint to duplicate either tool's responsibility. dbt and Cube are complementary components, not competing alternatives.&#x20;

[image](https://www.google.com/s2/favicons?domain=https://cube.dev\&sz=32)

Cube+1



## **What this makes possible**

[Business analytics dashboard with charts and revenue metrics](https://images.openai.com/static-rsc-4/ooevhrBTjlELBbB9qs8SdljmqF07pn-c6d1YOUjx5GyY8NygAytMDhG8Wm-XotnJQzyWhy6rhvQUh14BACSTul6YAaT8kYFWnGzLycrmf1is0bCIQQOUUfpYvtKiqatJuw5jAllovMPf405x1YeVAQRBMBCAfAjuZYypb2qVXX9tEiw8vS-XYXTP6Ucls4eb?purpose=inline)

**Embedded BI**

Dynamic charts, dashboards and exploration in Waypoint Builder.

[AI analytics you can trust - Omni Analytics](https://images.openai.com/static-rsc-4/DC1Jpc-7WBS5skrj7Zedrmf8uDIHdTalTSOZdGw4DLXHKsLvg2B3lupmEjqDiOLPe4X9C0DPA2zAYMKboAlOYN885OcNWON8L5I9tJoI_j7Sx0Ea50Dc0EE96Ah-IBeKg_bcYPPUkf4qLfHBA_H0iU5aWuXGicuZXMu4aa_MMTY?purpose=inline)

**AI analytics**

Agents discover certified measures and dimensions rather than inventing SQL.

[4U Executive KPI Power BI Report](https://images.openai.com/static-rsc-4/7lYINiUowJ2N-4B9xrD6L3q5qKr8-PWZJq7CpProsEuWalSsTVUxXClV_AgySZB3QDb3i4gp2NP9b-h2Vp96QoexneqlQ87G5ge4TGJw6S0IN4JH7noqUbWM0ZI51k4_RRvZe5cWW8dg_cKknoLwSlG46X-ENiYQUBVguAh5Tl0?purpose=inline)

**Reusable analytics APIs**

Other applications can consume the same governed semantic model.

[Column-Level Lineage, Model Performance, and Recommendations: ship trusted data products with dbt Explorer | dbt Developer Blog](https://images.openai.com/static-rsc-4/rK0BI-TARNqbMsWjLCrdlaUfoqswowNyaoeiwgloTBL0u6Xd8Unda2cBw6qTNxjyUUOK10NJiAAceHX9-H-u5JXK6WyBySIpXBdgZabR65EQa5fiRdfcyQMcnwOVZzXFx41lQN6CNZju3Ddv8f_39vmqGAf0LvukJ4HJf4SJ_20?purpose=inline)

**Data engineering**

Versioned transformations, incremental models, tests and lineage.

Cube's headless architecture and API-based consumption support this reuse across BI, embedded analytics and AI. Its MCP direction is also relevant: agents can discover governed metrics instead of generating arbitrary SQL against raw tables.&#x20;

[image](https://www.google.com/s2/favicons?domain=https://github.com\&sz=32)

GitHub+1



## **My architecture decision**

Approve the direction

I would establish this as a **Kamarkat Managed Analytics Platform Capability**, composed of:

- dbt Core — analytics transformation and modelling.
- Cube Core — semantic layer and governed analytics serving.
- Pluggable analytical data backends.
- Platform-managed lifecycle, scaling, security boundaries and observability.
- Model-provider integrations, initially Waypoint Business Ontology.

One nuance: I would call the capability **Semantic Analytics Platform** or **Managed Analytics Platform**, rather than saying dbt and Cube together are the semantic layer. Cube is the semantic layer; dbt is the transformation layer.

This is an idiomatic composable analytics architecture, not a bespoke analytics engine. The genuinely Waypoint-specific part is the ontology-to-dbt/Cube model integration, which is appropriate because that is where Waypoint's differentiated business model belongs.

**The strategic benefit:** Kamarkat becomes capable of providing analytics infrastructure to any product, while Waypoint becomes one consumer and one semantic-model provider. That makes the capability reusable without making Kamarkat dependent on Waypoint's business ontology.

-----------------

Correct. My previous design was too tightly coupled to the Business Ontology. **Waypoint must support multiple independent business authorities and corresponding model providers.** The Business Ontology should be the first implementation, not a platform-wide assumption or the only supported model.

I would change the architecture from a single ontology-to-analytics integration into a **pluggable, multi-model analytics architecture**.

## **1. Separate the authority contract from the analytics model contract**

Waypoint should define two independent contracts.

**A. Business authority**

An authority owns a particular domain of business meaning. It defines:

- Its concepts, entities and relationships.
- Its definitions and rules.
- Its identity, versioning and lifecycle.
- Its governance and authorization requirements.
- How its information is exposed to downstream consumers.

**B. Analytics model provider**

A model provider translates an authority's definitions into analytics artefacts:

- dbt models and transformations.
- Cube measures, dimensions and joins.
- Semantic metadata and lineage.
- Versioned model releases.
- Data-source mappings.

An authority does not need to be an analytics model provider itself. The integration between them is an explicit adapter.

## **2. Proposed architecture**

**Waypoint — authority registry**

Discovers and governs independently versioned authorities.

**Business Ontology**

Entities, relationships, business metrics and definitions

**Other authority**

A future independently governed business model

**Future authority**

Another domain-specific source of truth

**External authority**

An integrated third-party business model

**Waypoint — model-provider integrations**

Each authority can have one or more adapters that translate its definitions into analytics models.

**Kamarkat — managed analytics capability**

**dbt Core**

Transformation

**Cube Core**

Semantic serving

**Consumers**

Waypoint Builder · Agents · APIs · Embedded analytics · BI

## **3. Important design properties**

I would insist on these properties:

| Property              | Architectural requirement                                                        |
| --------------------- | -------------------------------------------------------------------------------- |
| Multiple authorities  | No assumption that one authority defines the entire business                     |
| Independent lifecycle | Each authority versions and evolves independently                                |
| Multiple providers    | An authority can expose different model providers                                |
| Provider independence | Analytics infrastructure does not understand authority-specific concepts         |
| Composability         | Models from different authorities can be combined when their contracts permit it |
| Governance            | Every model retains its originating authority and authorization requirements     |
| Reproducibility       | Model releases identify exact authority and provider versions                    |

One particularly important point: **do not force all authorities into a universal ontology.** That would merely replace the current Business Ontology coupling with a new, artificial abstraction. Define only the minimum interoperability contracts needed for discovery, identity, versioning, governance and model generation.

## **4. A further distinction: multiple authorities versus multiple models**

These are not the same thing.

For example:

- One Business Ontology authority could generate a financial analytics model and a customer analytics model.
- Two independent authorities could contribute to one combined analytics model.
- An authority could provide operational definitions without providing analytics models.
- An external authority could provide a model without Waypoint owning its underlying business definitions.

The architecture should allow all four cases.

## **5. My recommendation**

Approve this architectural direction

Adopt these as separate architectural concepts:

1. **Authority:** owns governed business meaning.
2. **Model Provider:** translates authority definitions into consumable models.
3. **Analytics Platform:** executes transformations and serves semantic queries.
4. **Consumer:** uses the resulting governed models.

The Business Ontology becomes the first Authority implementation, not the mandatory authority for every Waypoint capability.

This is the correction I would make to the previous design: **Waypoint owns an extensible authority ecosystem; Kamarkat owns reusable analytics infrastructure.** Neither should be coupled to a single authority or a single model provider.

-------------------

Yes. Your assumption is correct, and it exposes an important distinction in my previous example.

**Each business should have its own business-specific financial and customer analytics models, derived from that business's definitions—not shared models imposed by Waypoint.**

For example, consider two businesses:

- A SaaS company may define revenue around subscriptions, recurring revenue, churn, expansion and customer lifetime value.
- A manufacturing company may define revenue around orders, shipments, returns, production costs, margins and customer accounts.

Even if both have a metric called `revenue` or `customer_retention`, the underlying definitions, relationships, dimensions and calculations may differ.

## **The correct model**

I would represent it this way:

**Waypoint — Business A**

**Business A's Business Ontology**

Its own entities, relationships, definitions and rules.

**Financial Analytics Model A**

Business A's revenue, costs, margins and financial KPIs

**Customer Analytics Model A**

Business A's customer lifecycle, retention and segmentation

**Waypoint — Business B**

**Business B's Business Ontology**

Its own entities, relationships, definitions and rules.

**Financial Analytics Model B**

Business B's own financial definitions and KPIs

**Customer Analytics Model B**

Business B's own customer definitions and KPIs

**Kamarkat — shared platform infrastructure**

dbt Core and Cube Core execute and serve these independently generated models.

## **The architectural distinction**

There are three different levels:

| Level                      | What is shared?                                            |
| -------------------------- | ---------------------------------------------------------- |
| Analytics infrastructure   | dbt, Cube, database infrastructure and lifecycle           |
| Model-generation mechanism | Reusable generators, templates and integration contracts   |
| Business analytics models  | Business-specific definitions, transformations and metrics |

The first two are reusable platform capabilities. The third is business-specific.

One more nuance: a business could have multiple authorities, and each authority could contribute to multiple analytics models. Therefore, don't hardcode a one-ontology-to-two-models relationship either.

**My corrected recommendation:** Treat each analytics model as a business-scoped, versioned artefact generated from one or more explicitly identified authority versions. Kamarkat provides the shared execution and serving infrastructure; Waypoint provides the business-specific meaning and governance.

That is the more scalable abstraction.